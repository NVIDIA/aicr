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

package job

import (
	"context"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"log/slog"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
)

// Config holds the immutable configuration for a Deployer.
// Required: Clientset, Factory, Namespace, RunID, Entry.
// Other fields are optional and carry orchestrator-wide settings forwarded
// to the validator Job via env vars or pod spec fields.
type Config struct {
	// Clientset is the Kubernetes client used for Job/Pod operations.
	Clientset kubernetes.Interface
	// Factory is a namespace-scoped SharedInformerFactory started by the caller.
	Factory informers.SharedInformerFactory
	// Namespace is where the validator Job is deployed.
	Namespace string
	// RunID is the validation run identifier; used to derive Job/SA names.
	RunID string
	// Entry is the catalog entry describing the validator to deploy.
	Entry catalog.ValidatorEntry

	// CLIVersion is the CLI's own version string; empty is acceptable for dev
	// builds. Forwarded to the validator container via AICR_CLI_VERSION so the
	// validator can resolve images it references outside the catalog using the
	// same rewriting rules as catalog.Load.
	CLIVersion string
	// CLICommit is the git commit SHA, forwarded via AICR_CLI_COMMIT for
	// SHA-based image tag resolution in dev builds.
	CLICommit string
	// ServiceAccountName is the ServiceAccount the validator Job runs as.
	// Empty selects the per-run ServiceAccountName(RunID) that EnsureRBAC
	// creates.
	ServiceAccountName string
	// ImagePullSecrets are added to the validator pod spec.
	ImagePullSecrets []string
	// Tolerations are added to the validator pod spec.
	Tolerations []corev1.Toleration
	// NodeSelector is passed through to inner workloads via AICR_NODE_SELECTOR.
	NodeSelector map[string]string
	// ImageRegistryOverride overrides the image registry prefix for validator containers.
	ImageRegistryOverride string
	// ImageTagOverride overrides the resolved image tag for validator containers.
	ImageTagOverride string
	// ComponentRefs are resolved recipe components, used for dependencyAffinity resolution.
	ComponentRefs []recipe.ComponentRef
	// ExcludeControlPlaneNodes requires the validator pod to schedule on a
	// node without defaults.ControlPlaneNodeLabelKey. Set it only after
	// observing a Ready, schedulable node that lacks the label.
	ExcludeControlPlaneNodes bool

	// LogReader reads a finished validator container's stdout. Nil selects
	// pod.GetPodLogs; tests substitute a reader because envtest runs no
	// kubelet to serve logs.
	LogReader PodLogReader

	// Plan builds the Job plan in place of v1.BuildJobPlan, which plans no
	// scale Job: a scale scenario is not a catalog entry, mounts no snapshot
	// and constrains its own placement. Nil, the default, keeps the catalog
	// path. Entry is still required with it, because the deployer's naming,
	// timeout and result handling read the entry, not the plan.
	Plan func() (v1.JobPlan, error)

	// ObserveExecution makes WaitForCompletion observe every pod of the Job,
	// not only the terminal ones, so ClassifyExecution can tell a check that
	// never started from one whose outcome is merely unknown. It also appends
	// the classified state to the termination message HandleTimeout renders,
	// and to any ExtractResult message the container did not report itself.
	// It is opt-in because that message is pinned wording for the phases that
	// do not need the distinction.
	ObserveExecution bool
}

// PodLogReader reads one container's logs; pod.GetPodLogs has this shape.
type PodLogReader func(ctx context.Context, client kubernetes.Interface, namespace, podName, containerName string) (string, error)

// Deployer manages the lifecycle of a single validator Job.
type Deployer struct {
	config  Config
	jobName string    // Unique name generated client-side (set by DeployJob)
	jobUID  types.UID // Returned by the API server, possibly unknown after an interrupted apply.
	// jobStart is the apiserver-side moment Kubernetes began measuring the
	// Job's activeDeadlineSeconds, read off the apply response by DeployJob.
	// WaitForCompletion anchors its own deadline to it so both clocks share an
	// origin; zero until DeployJob succeeds.
	jobStart time.Time
	// lastTerminated is the last pod observed with a terminated validator
	// container while WaitForCompletion ran. It survives the Job controller
	// deleting the pod on activeDeadlineSeconds expiry, when the pod can no
	// longer be listed.
	lastTerminated *corev1.Pod
	// jobFailed records whether the Job ended with Failed=True when
	// WaitForCompletion last returned without error.
	jobFailed bool
	// extractedPod is the pod ExtractResult last read the check's outcome
	// from, nil when no pod was found. extractedPodErr is set instead when
	// the lookup failed, so the pod's absence is not established.
	extractedPod    *corev1.Pod
	extractedPodErr error
	// resultNonce is the v1.ResultNonceEnv value DeployJob gave the Job's
	// validator container. Image and platform lines are recorded only from
	// logs whose stamp carries it. Empty until DeployJob runs. While empty, no
	// image or platform line is recorded.
	resultNonce string
	// sawResultStamp reports that the logs read for this Job carried the
	// result-contract stamp bearing resultNonce. Only the validator container
	// can read that nonce, so it is the orchestrator's evidence that the
	// container ran. It is set by captureValidatorOutput and read by
	// HandleTimeout; it stays false while resultNonce is empty.
	sawResultStamp bool
	// execution is what the Job's pods were observed to establish about
	// whether any of them ever ran. It stays zero — and so classifies as
	// ctrf.ScaleExecutionUnknown — unless Config.ObserveExecution is set and
	// WaitForCompletion ran.
	execution pod.JobExecution
}

// Execution returns what the Job's pods were observed to establish about
// whether any of them ever ran. It is meaningful only after
// WaitForCompletion has returned, and only when Config.ObserveExecution is
// set; otherwise it is the zero observation, which ClassifyExecution reads as
// ctrf.ScaleExecutionUnknown.
//
// This is the raw observation. Do NOT pass it straight to ClassifyExecution:
// whether its continuity still stands depends on why the wait ended, and an
// interrupted run leaves a whole-looking observation that covers only part of
// the Job. HandleTimeout classifies through observationFor for that reason.
func (d *Deployer) Execution() pod.JobExecution { return d.execution }

// ObservesExecution reports whether this Deployer was configured to take the
// second pod observation. A caller that requires the never-started verdict,
// as a scale run does, can assert on it without having to provoke the
// observation itself, which no fake cluster reproduces reliably.
func (d *Deployer) ObservesExecution() bool { return d.config.ObserveExecution }

// NewDeployer creates a Deployer for a single validator catalog entry.
func NewDeployer(cfg Config) *Deployer {
	return &Deployer{config: cfg}
}

// JobName returns the Kubernetes Job name assigned by the API server.
// Empty until DeployJob is called.
func (d *Deployer) JobName() string {
	return d.jobName
}

// serviceAccountName returns the ServiceAccount the validator Job runs as.
func (d *Deployer) serviceAccountName() string {
	if d.config.ServiceAccountName != "" {
		return d.config.ServiceAccountName
	}
	return ServiceAccountName(d.config.RunID)
}

// DeployJob creates the validator Job using server-side apply.
// A unique name is generated and the Job is applied with the aicr-validator field manager.
func (d *Deployer) DeployJob(ctx context.Context) error {
	// Build JobPlan from deployer configuration
	plan, err := d.buildPlan()
	if err != nil {
		return err
	}
	if d.config.ExcludeControlPlaneNodes {
		requireNonControlPlaneNode(plan.Affinity)
	}

	// Use the job name from the plan
	d.jobName = plan.JobName
	d.jobUID = ""
	d.resultNonce = rand.Text()
	plan.Env = append(plan.Env, corev1.EnvVar{Name: v1.ResultNonceEnv, Value: d.resultNonce})

	// Best-effort: warn if any dependencyAffinity selector matches zero
	// pods at deploy time. Catches silent label drift on dependency-chart
	// bumps (e.g., kube-prometheus-stack relabels its Prometheus pods).
	// Logging only — we don't block deploy, because the scheduler will
	// surface a hard match miss as Pending if the affinity is `required`.
	if plan.Affinity != nil && plan.Affinity.PodAffinity != nil {
		for _, w := range scanMissingPodAffinityDeps(ctx, d.config.Clientset, plan.Affinity.PodAffinity) {
			attrs := []any{
				"validator", d.config.Entry.Name,
				"namespace", w.Namespace,
				"selector", w.Selector,
				"reason", w.Reason,
			}
			if w.Err != nil {
				attrs = append(attrs, "error", w.Err)
			}
			slog.Warn(w.Message, attrs...)
		}
	}

	// Render Job ApplyConfiguration from plan
	jobApply := v1.RenderPlanToApplyConfig(plan, plan.JobName)

	// Apply the Job with server-side apply
	applied, err := d.config.Clientset.BatchV1().Jobs(d.config.Namespace).Apply(
		ctx, jobApply, metav1.ApplyOptions{FieldManager: labels.ValueAICR, Force: true})
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to apply Job %s", plan.JobName), err)
	}

	d.jobName = applied.Name
	d.jobUID = applied.UID
	d.jobStart = observedJobStart(applied)

	slog.Debug("validator Job applied",
		"job", d.jobName,
		"validator", d.config.Entry.Name,
		"namespace", d.config.Namespace,
		"jobStart", d.jobStart)

	return nil
}

// buildPlan returns the Job plan: Config.Plan's when the caller supplied one,
// otherwise the catalog plan built from this Deployer's configuration.
func (d *Deployer) buildPlan() (v1.JobPlan, error) {
	if d.config.Plan != nil {
		return d.config.Plan()
	}
	return v1.BuildJobPlan(
		d.config.Entry,
		d.config.RunID,
		d.config.Namespace,
		d.config.CLIVersion,
		d.config.CLICommit,
		d.serviceAccountName(),
		d.config.ImagePullSecrets,
		d.config.Tolerations,
		d.config.NodeSelector,
		d.config.ImageRegistryOverride,
		d.config.ImageTagOverride,
		d.config.ComponentRefs,
	)
}

// observedJobStart returns the apiserver-side moment Kubernetes started
// measuring the Job's activeDeadlineSeconds.
//
// status.startTime is the field the Job controller measures against, but it
// stamps it on its first reconcile, so it is normally still absent from the
// response to the create/apply that produced the Job. creationTimestamp is the
// fallback: it is never later than status.startTime, which keeps any deadline
// derived from it on the earlier-expiring side. A nil Job, or one the apiserver
// returned without either timestamp, yields the zero time — see
// v1.OrchestratorWaitFor for how callers treat that.
func observedJobStart(job *batchv1.Job) time.Time {
	if job == nil {
		return time.Time{}
	}
	if job.Status.StartTime != nil {
		return job.Status.StartTime.Time
	}
	return job.CreationTimestamp.Time
}

// Stable reason codes for affinityScanWarning, suitable for log filtering
// and metric labels. Kept short and ASCII so they round-trip through any
// downstream sink without escaping.
const (
	affinityScanReasonZeroMatch         = "zero-match"
	affinityScanReasonLookupFailed      = "lookup-failed"
	affinityScanReasonMalformedSelector = "malformed-selector"
)

// affinityScanWarning is a structured record of a single dependencyAffinity
// scan finding. Returned by scanMissingPodAffinityDeps so callers can emit
// stable-message slog records with queryable attrs rather than embedding
// namespace/selector inside the log message text.
type affinityScanWarning struct {
	// Message is the human-readable slog message. Stable across invocations
	// so log aggregators can group by msg.
	Message string
	// Namespace is the namespace that was Listed. Empty when the warning is
	// not namespace-scoped (e.g., a malformed selector skipped before any
	// List call).
	Namespace string
	// Selector is the best-effort string form of the term's LabelSelector.
	// Always populated (may be empty when the selector itself was malformed
	// before formatting succeeded).
	Selector string
	// Reason is one of the affinityScanReason* constants.
	Reason string
	// Err is the underlying error for lookup-failed / malformed-selector
	// reasons; nil for zero-match.
	Err error
}

// scanMissingPodAffinityDeps lists pods for each PodAffinityTerm in pa and
// returns one affinityScanWarning per term whose selector matched zero pods
// in the listed namespace at deploy time, plus warnings for malformed
// selectors and List errors. The returned slice is nil when every term
// matches at least one pod or when pa has no terms.
//
// This is a defensive check against silent dependency-chart label drift —
// if e.g. kube-prometheus-stack changes its pod labels in a future chart
// release, the affinity term becomes a no-op (preferred) or blocks scheduling
// (required) without an actionable error. The warning is intended for log
// grep / triage. We do NOT fail closed because:
//   - preferred affinity is best-effort by design; the orchestrator schedules
//     wherever the scheduler picks if no match exists,
//   - required affinity already surfaces a mismatch as Pending via the
//     scheduler, which is more authoritative than this point-in-time list.
//
// Each List uses a short per-namespace timeout (defaults.PodAffinitySelectorLookupTimeout)
// so a slow or unreachable apiserver doesn't delay Job deploy.
//
// Intentional coverage gaps (silent skips):
//   - term.NamespaceSelector is not resolved. AICR's BuildOrchestratorAffinity
//     always populates Namespaces from the resolved component ref's namespace,
//     so this case is unreachable from the catalog path. External callers
//     populating NamespaceSelector instead of Namespaces will get no scan
//     coverage for those terms.
//   - term.LabelSelector == nil is skipped without warning. Same reason —
//     AICR always sets it; this guard is defense-in-depth against a malformed
//     externally-built PodAffinity reaching the scanner.
func scanMissingPodAffinityDeps(ctx context.Context, client kubernetes.Interface, pa *corev1.PodAffinity) []affinityScanWarning {
	if pa == nil {
		return nil
	}

	terms := make([]corev1.PodAffinityTerm, 0,
		len(pa.RequiredDuringSchedulingIgnoredDuringExecution)+
			len(pa.PreferredDuringSchedulingIgnoredDuringExecution))
	terms = append(terms, pa.RequiredDuringSchedulingIgnoredDuringExecution...)
	for _, w := range pa.PreferredDuringSchedulingIgnoredDuringExecution {
		terms = append(terms, w.PodAffinityTerm)
	}

	var warnings []affinityScanWarning
	for _, term := range terms {
		// Stop early on cancellation. Continuing here would only emit a
		// "selector lookup failed; error=context canceled" warning per
		// remaining (term, namespace) pair, turning one cancellation into
		// N misleading apiserver-flake warnings.
		if ctx.Err() != nil {
			return warnings
		}
		// See coverage-gap notes on the function doc: terms with nil
		// LabelSelector or empty Namespaces are intentionally not scanned.
		if term.LabelSelector == nil || len(term.Namespaces) == 0 {
			continue
		}
		// Use LabelSelectorAsSelector (not FormatLabelSelector, which is a
		// display helper that returns "<error>" / "<none>" sentinel strings
		// the apiserver then rejects as malformed). This produces a string
		// that round-trips through labels.Parse and is accepted as
		// ListOptions.LabelSelector.
		sel, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
		if err != nil {
			warnings = append(warnings, affinityScanWarning{
				Message: "dependencyAffinity selector is malformed; skipping lookup",
				Reason:  affinityScanReasonMalformedSelector,
				Err:     err,
			})
			continue
		}
		selector := sel.String()
		for _, ns := range term.Namespaces {
			if ctx.Err() != nil {
				return warnings
			}
			listCtx, cancel := context.WithTimeout(ctx, defaults.PodAffinitySelectorLookupTimeout)
			pods, err := client.CoreV1().Pods(ns).List(listCtx, metav1.ListOptions{
				LabelSelector: selector,
				Limit:         1,
			})
			cancel()
			if err != nil {
				warnings = append(warnings, affinityScanWarning{
					Message:   "dependencyAffinity selector lookup failed; affinity may not behave as intended",
					Namespace: ns,
					Selector:  selector,
					Reason:    affinityScanReasonLookupFailed,
					Err:       err,
				})
				continue
			}
			if len(pods.Items) == 0 {
				warnings = append(warnings, affinityScanWarning{
					Message:   "dependencyAffinity selector matched zero pods at deploy time; affinity term will be a no-op until matching pods appear",
					Namespace: ns,
					Selector:  selector,
					Reason:    affinityScanReasonZeroMatch,
				})
			}
		}
	}
	return warnings
}

// matchesApply identifies a persisted Job when cancellation lost the apply
// response. Another attempt can use the same run and validator labels.
func (d *Deployer) matchesApply(job *batchv1.Job) bool {
	if d.resultNonce == "" || job.Labels[labels.RunID] != d.config.RunID ||
		job.Labels[labels.Validator] != d.config.Entry.Name {

		return false
	}
	for _, container := range job.Spec.Template.Spec.Containers {
		if container.Name != ValidatorContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == v1.ResultNonceEnv {
				return env.Value == d.resultNonce
			}
		}
	}
	return false
}

// CleanupJob requests foreground deletion of this validator's Job. A
// replacement under the same name must survive retries and cancellation.
func (d *Deployer) CleanupJob(ctx context.Context) error {
	if d.jobName == "" {
		return nil
	}
	jobs := d.config.Clientset.BatchV1().Jobs(d.config.Namespace)
	if d.jobUID == "" {
		current, err := jobs.Get(ctx, d.jobName, metav1.GetOptions{})
		if err != nil {
			return k8s.IgnoreNotFound(err)
		}
		if !d.matchesApply(current) {
			return errors.New(errors.ErrCodeConflict,
				fmt.Sprintf("cannot identify Job %s as this validator attempt", d.jobName))
		}
		d.jobUID = current.UID
	}
	propagation := metav1.DeletePropagationForeground
	err := jobs.Delete(ctx, d.jobName, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &d.jobUID},
		PropagationPolicy: &propagation,
	})
	return k8s.IgnoreNotFound(err)
}

// WaitForCompletion watches the Job until it reaches a terminal state
// (Complete or Failed). Returns nil for both — the caller uses ExtractResult
// to determine pass/fail/skip from the exit code.
//
// Returns error only for infrastructure failures (watch error, timeout).
// Job failure (exit != 0) is NOT an error return — that decision lives here
// in the validator orchestrator, not in the shared pod.WaitForJobTerminal
// helper, which intentionally treats both Complete and Failed Jobs as
// legitimate completions and lets the caller classify them.
//
// The wait is anchored to the Job's observed start time rather than to the
// moment this method was called, so it and the Job's own activeDeadlineSeconds
// are measured from the same origin. v1.OrchestratorWaitFor extends it past the
// Job deadline by the pod's SIGTERM window (v1.WaitEnvelopeFor), so a check
// terminated at the deadline can finish cleanup and report before the run is
// classified. While waiting, the Job's pods are observed so the check's last
// terminated status survives the Job controller deleting the pod at the
// deadline (issue #1632).
//
// The origin is usually the Job's creationTimestamp, because the Job controller
// stamps status.startTime after the apply response was read. When the wait
// times out or the apiserver fails it, rebasedJobStart re-reads the Job and,
// if the controller started it later than that fallback, the wait resumes to
// the Job's real envelope instead of classifying a check that is still inside
// its deadline as timed out.
func (d *Deployer) WaitForCompletion(ctx context.Context, timeout time.Duration) error {
	observer := pod.ObserveJobPods(ctx, d.config.Clientset, d.config.Namespace, d.jobName, ValidatorContainerName)
	defer func() {
		if last := observer.Stop(); last != nil {
			d.lastTerminated = last
		}
	}()
	d.jobFailed = false
	if d.config.ObserveExecution {
		// A second observation, because the first narrows to terminal pods:
		// that field selector is why it cannot say whether a pod ever ran.
		exec := pod.ObserveJobExecution(ctx, d.config.Clientset, d.config.Namespace, d.jobName, ValidatorContainerName)
		defer func() { d.execution = exec.Stop() }()
	}
	jobStart := d.jobStart
	for {
		// pod.WaitForJobTerminal already returns structured errors with proper
		// codes: ErrCodeTimeout for its own deadline, ErrCodeUnavailable when
		// the apiserver failed the wait (an outage lasting to the deadline, or
		// a resync failure retrying cannot fix), ErrCodeCanceled on operator
		// abort, ErrCodeInternal otherwise. Propagate as-is so callers can tell an outage from a slow check.
		waitTimeout := v1.OrchestratorWaitFor(jobStart, time.Now(), timeout)
		terminal, err := pod.WaitForJobTerminal(ctx, d.config.Clientset, d.config.Namespace, d.jobName, waitTimeout)
		if err == nil {
			d.jobFailed = jobConditionTrue(terminal, batchv1.JobFailed)
			return nil
		}
		rebased, ok := d.rebasedJobStart(ctx, err, jobStart, timeout)
		if !ok {
			return err
		}
		jobStart = rebased
	}
}

// rebasedJobStart reports whether a wait that failed with waitErr should
// resume, and from which origin. It does only when the wait timed out or the
// apiserver failed it, the Job now carries a status.startTime later than the
// origin the wait used, and the Job's envelope measured from that start has
// not yet passed. An outage that lasts to the provisional deadline ends the
// wait as unavailable, not timed out, and still needs the correction. A later
// start is required, so each distinct start time rebases the wait at most
// once; a failed read, an absent start time, or an elapsed envelope leaves the
// error as is.
func (d *Deployer) rebasedJobStart(ctx context.Context, waitErr error, jobStart time.Time, timeout time.Duration) (time.Time, bool) {
	timedOut := stderrors.Is(waitErr, errors.New(errors.ErrCodeTimeout, ""))
	unavailable := stderrors.Is(waitErr, errors.New(errors.ErrCodeUnavailable, ""))
	if ctx.Err() != nil || (!timedOut && !unavailable) {
		return time.Time{}, false
	}

	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()

	job, err := d.config.Clientset.BatchV1().Jobs(d.config.Namespace).Get(ctx, d.jobName, metav1.GetOptions{})
	if err != nil {
		slog.Debug("failed to read Job start time after wait expired", "job", d.jobName, "error", err)
		return time.Time{}, false
	}
	if job.Status.StartTime == nil {
		return time.Time{}, false
	}
	started := job.Status.StartTime.Time
	if !started.After(jobStart) || !started.Add(v1.WaitEnvelopeFor(timeout)).After(time.Now()) {
		return time.Time{}, false
	}
	slog.Debug("rebasing Job wait onto status.startTime",
		"job", d.jobName, "creationTimestamp", jobStart, "startTime", started)
	return started, true
}

// WaitForPodTermination waits until all pods of the Job are terminal or absent,
// including pods in their deletion grace period and overlapping replacements,
// so per-run RBAC is not revoked while a pod may still use it. The supplied
// context bounds the entire wait; API failures remain errors. See
// pod.WaitForJobPodsTermination.
func (d *Deployer) WaitForPodTermination(ctx context.Context) error {
	return pod.WaitForJobPodsTermination(ctx, d.config.Clientset, d.config.Namespace, d.jobName)
}

// KilledBeforeTeardown reports whether the Job WaitForCompletion last waited
// for ended Failed because its validator pod was killed rather than exiting
// on its own, so the check's own teardown cannot be assumed to have run. It
// classifies the pod ExtractResult last read and makes no API call. The pod
// counts as killed when it is confirmed that no terminated validator
// container is recorded, when the validator container was OOMKilled or
// exited with code 137 (SIGKILL), or when the pod was evicted. It is false for
// a Complete Job, for a wait that returned an error, and for a check that
// exited on its own, even on a pod marked as a disruption target. When
// ExtractResult's pod lookup failed, it returns false and that error, since
// the pod's fate is unknown.
func (d *Deployer) KilledBeforeTeardown() (bool, error) {
	if !d.jobFailed {
		return false, nil
	}
	if d.extractedPodErr != nil {
		return false, errors.Wrap(errors.ErrCodeInternal, "failed to read the validator pod's termination record", d.extractedPodErr)
	}
	return validatorKilled(d.extractedPod), nil
}

// exitCodeSIGKILL is a container's exit code after SIGKILL (128+9).
const exitCodeSIGKILL int32 = 137

// validatorKilled reports whether p's validator container was killed instead
// of exiting on its own. p is nil only when no pod is recorded at all (its
// node was lost, or the pod was removed before the kubelet reported an exit).
// It was killed when p is nil or has no terminated validator container, when
// the container was OOMKilled or exited with SIGKILL's code, or when p was
// evicted. Any other exit, a caught or uncaught SIGTERM included, ended on
// its own. A DisruptionTarget condition is not consulted: it can linger on a
// pod whose disruption never happened, and a recorded exit is the stronger
// evidence; a disrupted pod that never reported an exit has no record.
func validatorKilled(p *corev1.Pod) bool {
	cs, found := pod.ContainerStatus(p, ValidatorContainerName)
	if !found || cs.State.Terminated == nil {
		return true
	}
	t := cs.State.Terminated
	return t.Reason == containerReasonOOMKilled || t.ExitCode == exitCodeSIGKILL ||
		p.Status.Reason == podReasonEvicted
}

// jobConditionTrue reports whether job carries condType with status True.
func jobConditionTrue(job *batchv1.Job, condType batchv1.JobConditionType) bool {
	if job == nil {
		return false
	}
	for _, c := range job.Status.Conditions {
		if c.Type == condType && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
