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
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// ValidatorContainerName is the required name for the validator container.
	// This is part of the validator package contract to ensure sidecar-safety.
	ValidatorContainerName = "validator"

	// validatorExitFailed is the container exit code that ctrf maps to
	// StatusFailed. Used when a Job-level condition is a definitive verdict
	// even though no container status survives to report it.
	validatorExitFailed int32 = 1

	// validatorExitSkipped is the container exit code that ctrf maps to
	// StatusSkipped.
	validatorExitSkipped int32 = 2

	// containerReasonOOMKilled and podReasonEvicted are the kubelet's
	// terminated-container and pod status reasons for an OOM kill and an
	// eviction.
	containerReasonOOMKilled = "OOMKilled"
	podReasonEvicted         = "Evicted"
)

// ExtractResult reads the exit code, termination message, and stdout from the
// "validator" container in a completed validator pod.
//
// CONTRACT: The container name MUST be "validator". This is a frozen public
// contract of the validator package to ensure sidecar-safety — ExtractResult
// will only read from the "validator" container, ignoring any sidecar containers
// that may be injected by external controllers (e.g., log streaming, result
// processing).
//
// Returns a ValidatorResult regardless of how the container terminated — the
// caller maps the result to a CTRF status.
//
// This method must be called after WaitForCompletion returns, when the Job is
// in a terminal state (Complete or Failed).
//
// When Config.ObserveExecution is set and the container reported no verdict of
// its own, the same bounded " (execution ...)" suffix HandleTimeout appends
// follows the message. A Job that outlives its deadline ends here rather than
// in HandleTimeout, because the Job controller gives up before the
// orchestrator's wait envelope does, and it is exactly the run that never
// started whose pending reason the suffix carries.
func (d *Deployer) ExtractResult(ctx context.Context) *ctrf.ValidatorResult {
	result := d.extractResult(ctx)
	if d.config.ObserveExecution && !result.FromContainer {
		obs := d.observationFor(nil)
		result.TerminationMsg = appendExecution(result.TerminationMsg,
			ClassifyExecution(d.sawResultStamp, obs), obs)
	}
	return result
}

func (d *Deployer) extractResult(ctx context.Context) *ctrf.ValidatorResult {
	result := d.newResult()

	// Find the pod for this Job
	jobPod, err := d.getPodForJob(ctx)
	if err != nil {
		// Pod was never created, was deleted externally, or — the common
		// case — the Job controller killed and deleted it on
		// activeDeadlineSeconds expiry. The Job object still records why,
		// so classify from its Failed condition instead of reporting a bare
		// "pod not found" (see issue #2186).
		lookup := sync.OnceValues(func() (*corev1.Pod, error) {
			// A failed List says nothing about the pod, so skip a second one.
			if !stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
				if d.lastTerminated != nil {
					return d.lastTerminated, nil
				}
				return nil, err
			}
			return d.terminatedPodLookup(ctx)
		})
		termPod := func() *corev1.Pod {
			p, _ := lookup()
			return p
		}
		var failReason string
		result.ExitCode, result.TerminationMsg, failReason = d.missingPodOutcome(ctx, err, termPod)
		if failReason != "" {
			setExtra(result, ctrf.ExtraKeyFailReason, failReason)
		}
		d.extractedPod, d.extractedPodErr = lookup()
		if d.extractedPod != nil {
			d.recordValidatorImage(d.extractedPod, result)
		}
		return result
	}
	d.extractedPod, d.extractedPodErr = jobPod, nil

	d.recordValidatorImage(jobPod, result)

	// Extract container status from "validator" container
	cs, found := pod.ContainerStatus(jobPod, ValidatorContainerName)
	if !found {
		result.ExitCode = -1
		result.TerminationMsg = fmt.Sprintf("container %q not found (validator package contract)", ValidatorContainerName)
		return result
	}
	switch {
	case cs.State.Terminated != nil:
		result.ExitCode, result.FromContainer = cs.State.Terminated.ExitCode, true
		result.TerminationMsg = boundTerminationMsg(cs.State.Terminated.Message, defaults.ValidatorMaxTerminationMsgBytes)
		if cs.State.Terminated.Reason == containerReasonOOMKilled {
			result.TerminationMsg = "Container OOMKilled"
		}
		result.StartTime = cs.State.Terminated.StartedAt.Time
		result.CompletionTime = cs.State.Terminated.FinishedAt.Time
		result.Duration = result.CompletionTime.Sub(result.StartTime)

	case cs.State.Waiting != nil:
		// Container never started (image pull failure, etc.)
		result.ExitCode = -1
		result.TerminationMsg = fmt.Sprintf("%s: %s", cs.State.Waiting.Reason, cs.State.Waiting.Message)
		return result // No logs to capture

	case cs.State.Running != nil:
		// Should not happen after WaitForCompletion, but handle defensively
		result.ExitCode = -1
		result.TerminationMsg = "container still running after wait completed"
	}

	stamped := d.captureValidatorOutput(ctx, jobPod.Name, result)
	recordUnexplainedSkip(result, stamped)
	return result
}

// recordUnexplainedSkip records why an exit 2 with no termination message is
// not a deliberate skip (ADR-034, crash classification): validators.Run writes
// one for every deliberate skip, so such an exit is a crash when the result
// carries the runner's stamp, and unattributed when it does not. The code
// replaces any skipReason the check printed. The CTRF status stays skipped.
func recordUnexplainedSkip(result *ctrf.ValidatorResult, stamped bool) {
	if !result.FromContainer || result.ExitCode != validatorExitSkipped || strings.TrimSpace(result.TerminationMsg) != "" {
		return
	}
	code := ctrf.SkipReasonUnattributed
	if stamped {
		code = ctrf.SkipReasonCrashed
	}
	setExtra(result, ctrf.ExtraKeySkipReason, code)
}

// setExtra sets one of result's Extra values, creating the map.
func setExtra(result *ctrf.ValidatorResult, key, value string) {
	if result.Extra == nil {
		result.Extra = make(map[string]string, 1)
	}
	result.Extra[key] = value
}

// captureValidatorOutput reads the validator container's stdout into result
// and applies the fail-closed rule of #3703: a check is credited only from
// output the orchestrator actually read. Every structured marker a check
// emits (skipReason, coverage counts, observationOnly, resultSchema, images)
// rides stdout, so an exit-0 result whose logs could not be read is a pass
// the orchestrator cannot vouch for. It is reported as `other` with the read
// error, in the shape missingPodOutcome uses for a vanished pod, never as a
// clean pass. A result that already failed keeps its exit code and
// termination message, since the verdict does not depend on the output. The
// read error is logged. Image and platform lines are recorded only when the
// first Extra line that parses carries the Job's result nonce and a
// resultSchema stamp that passes ctrf.TrustsReportedImages, and the same
// rule decides whether the stamp's ValidationInput version is recorded. In a
// validator built on validators.Run, relayed output cannot supply that stamp,
// and processes the check starts do not inherit the nonce.
//
// It reports whether the output carried the runner's stamp with the Job's
// nonce.
func (d *Deployer) captureValidatorOutput(ctx context.Context, podName string, result *ctrf.ValidatorResult) (stamped bool) {
	logs, attempts, logErr := d.readValidatorLogs(ctx, podName)
	switch {
	case logErr != nil && result.ExitCode == 0:
		result.ExitCode = -1
		result.TerminationMsg = boundTerminationMsg(fmt.Sprintf(
			"result output unavailable: logs of pod %s could not be read after %d attempt(s), so the check's passing exit code is not credited: %v",
			podName, attempts, logErr), defaults.ValidatorMaxTerminationMsgBytes)
	case logErr != nil:
		slog.Warn("failed to capture pod logs", "pod", podName, "error", logErr)
	case logs != "":
		stamped = d.applyLogSentinels(result, logs, podName)
	}
	return stamped
}

// applyLogSentinels folds the sentinel payloads of logs into result and
// records on d whether the logs carried the Job's result nonce. It reports
// whether they carried the runner's stamp: that nonce and a resultSchema that
// passes ctrf.TrustsReportedImages. Split from
// captureValidatorOutput so the trust rules below can be exercised against a
// log the orchestrator never had to fetch.
func (d *Deployer) applyLogSentinels(result *ctrf.ValidatorResult, logs, podName string) (stamped bool) {
	var s sentinels
	s, result.Stdout = processValidatorLogs(logs, d.resultNonce)
	result.Extra, result.RuntimeProvenance = s.extra, s.prov
	// The nonce alone, deliberately: it is the half of the stamp that
	// reaches the validator container and nothing outside it, while the
	// resultSchema value is just text any relayed output could carry.
	// It is not a secret from the container's own children (see
	// ClassifyExecution), only from everything beyond the pod. Image and
	// platform lines want both, because the schema also says the runner's
	// contract is new enough to have meant them; execution means only
	// "this container wrote this".
	d.sawResultStamp = d.resultNonce != "" && s.nonce == d.resultNonce
	// The scale record is nonce-gated on its OWN line, not on the stamp:
	// the stamp is written once before the check runs, while a scale
	// line can be relayed from any process the check starts, and the
	// last one wins. parseSentinels has already dropped every line whose
	// nonce is not the Job's, so what survives here the container wrote.
	result.Scale = s.scale
	stamped = ctrf.TrustsReportedImages(s.schema) && d.sawResultStamp
	if !stamped {
		if len(s.images) > 0 || s.platform != "" {
			// Quoted and capped, since an unstamped log can take the
			// stamp from relayed text.
			slog.Warn("ignoring image and platform lines without the runner's result stamp",
				"pod", podName, "resultSchema", strconv.Quote(s.schema[:min(len(s.schema), defaults.ValidatorMaxStdoutLineLength)]),
				"nonceMatches", d.resultNonce != "" && s.nonce == d.resultNonce)
		}
		s.images, s.platform, s.inputVersion = nil, "", ""
	}
	result.InputVersion = parseInputVersion(s.inputVersion)
	if len(result.Images) == 1 {
		result.Images[0].Platform = s.platform
	}
	reported := s.images
	if room := max(defaults.ValidatorMaxImageRecords-len(result.Images), 0); len(reported) > room {
		slog.Warn("dropping validator image records over the cap",
			"pod", podName, "dropped", len(reported)-room, "cap", defaults.ValidatorMaxImageRecords)
		reported = reported[:room]
	}
	result.Images = append(result.Images, reported...)
	return stamped
}

// observationFor returns the execution observation as the given wait cause
// leaves it standing.
//
// An interrupted run is reported as discontinuous however whole the
// observation looked: the operator ended it, so the window it covers is not
// the Job's lifetime but however much of it had elapsed, and a pod that had
// not started yet may simply have been seconds away. Continuity is what
// licenses the never-started claim, so without this a Ctrl-C two seconds in
// renders "canceled: validation run was interrupted ... (execution
// never-started)" — the orchestrator blaming the cluster for a run it
// stopped itself.
//
// A deadline expiry is NOT interrupted in this sense: the orchestrator
// waited exactly as long as it promised to, so a pod that never started in
// that window never started.
func (d *Deployer) observationFor(waitCause error) pod.JobExecution {
	obs := d.execution
	if isCanceledCause(waitCause) {
		obs.Continuous = false
	}
	return obs
}

// parseInputVersion returns the ValidationInput version a stamp reports, and
// zero for a value that is not a canonical positive decimal.
func parseInputVersion(stamp string) int {
	version, err := strconv.Atoi(stamp)
	if err != nil || version < 1 || strconv.Itoa(version) != stamp {
		return 0
	}
	return version
}

// newResult returns an empty result for d's check that records the Job's
// planned image with no digest. A check with a Job may have run even when its
// pod cannot be read.
func (d *Deployer) newResult() *ctrf.ValidatorResult {
	result := &ctrf.ValidatorResult{
		Name:  d.config.Entry.Name,
		Phase: d.config.Entry.Phase,
	}
	if d.config.Entry.Image != "" {
		result.Images = []ctrf.PodImage{{Image: d.config.Entry.Image}}
	}
	return result
}

// recordValidatorImage sets result.Images to the image p's spec names for the
// validator container, and leaves result unchanged when p has none. Call it
// before captureValidatorOutput, which sets that image's platform and appends
// the images the validator reports.
func (d *Deployer) recordValidatorImage(p *corev1.Pod, result *ctrf.ValidatorResult) {
	if img, ok := ctrf.ContainerImage(p, ValidatorContainerName); ok {
		result.Images = []ctrf.PodImage{img}
	}
}

// readValidatorLogs reads the validator container's logs, retrying once
// after ValidatorLogReadRetryDelay so a transient apiserver or kubelet error
// does not by itself turn a pass into an unreadable result. The pause is cut
// short by ctx; a context already done returns the last read error. attempts
// is how many reads were made, so the message reports what happened rather
// than the configured maximum.
func (d *Deployer) readValidatorLogs(ctx context.Context, podName string) (logs string, attempts int, err error) {
	read := d.config.LogReader
	if read == nil {
		read = pod.GetPodLogs
	}
	var lastErr error
	for attempts = 1; attempts <= defaults.ValidatorLogReadAttempts; attempts++ {
		logs, err := read(ctx, d.config.Clientset, d.config.Namespace, podName, ValidatorContainerName)
		if err == nil {
			return logs, attempts, nil
		}
		lastErr = err
		if attempts == defaults.ValidatorLogReadAttempts {
			break
		}
		slog.Warn("failed to read validator pod logs; retrying", "pod", podName, "attempt", attempts, "error", err)
		select {
		case <-ctx.Done():
			return "", attempts, lastErr
		case <-time.After(defaults.ValidatorLogReadRetryDelay):
		}
	}
	return "", min(attempts, defaults.ValidatorLogReadAttempts), lastErr
}

// missingPodOutcome classifies an ExtractResult run whose Job pod could not be
// found, returning the exit code and termination message to report. termPod
// returns the validator's last known terminated pod, or nil. It is called only
// after the Job's condition is read.
//
// The dominant cause is not a vanished pod but a deadline: when a validator Job
// exceeds its activeDeadlineSeconds, the Job controller kills the pod AND
// deletes it, so the pod lookup legitimately finds nothing. Reporting the raw
// "pod not found" there mislabels a reproducible, deadline-bounded failure as
// an inconclusive infrastructure error (StatusOther), burying the fact that the
// Job never reached a passing verdict in the time it was given (issue #2186).
//
// The Job object outlives its pod and still carries the reason, so:
//
//   - Failed/DeadlineExceeded — a definitive verdict: the validator Job did not
//     succeed within its own deadline. Reported as exit code 1 (StatusFailed)
//     with the deadline named, so the operator reads "this check did not pass
//     in time", not "the infrastructure hiccuped". Note this says nothing about
//     whether the container body ever ran: a pod that stayed Pending for the
//     whole deadline (see the required dependency-affinity case documented in
//     pkg/validator/v1/affinity.go) reaches the same condition, and the two are
//     indistinguishable from Job status once the pod is deleted (issue #2189).
//     The wording below is deliberately about the Job, not the check body.
//   - Any other Failed condition — the reason and message are surfaced for
//     diagnosis, but the exit code stays -1 (StatusOther): the pod is gone and
//     the underlying container verdict is genuinely unknown.
//   - No terminal Failed condition (or the Job itself cannot be read) — the
//     original "pod not found" wording is preserved verbatim.
//
// Both branches remain blocking (ctrf.IsFailingStatus covers failed and other), so
// this changes only diagnostic fidelity, never whether the phase fails.
//
// failReason is ctrf.FailReasonDeadlineExceeded for a Job that outlived its
// deadline: the check reached no verdict of its own, which the result
// classifier reads as indeterminate while the status stays failed.
func (d *Deployer) missingPodOutcome(ctx context.Context, findErr error, termPod func() *corev1.Pod) (exitCode int32, msg, failReason string) {
	notFound := fmt.Sprintf("pod not found for Job %s: %v", d.jobName, findErr)

	// Only a CONFIRMED absence licenses a Job-condition diagnosis.
	// GetPodForJob distinguishes "every candidate is gone" (ErrCodeNotFound)
	// from "the List itself failed" (ErrCodeInternal); an apiserver hiccup is
	// the latter, and it establishes nothing about the pod. Promoting it to a
	// definitive verdict on the strength of a Job condition alone would flatten
	// an ambiguous lookup into a claim the controller deleted the pod, which is
	// exactly the failure mode the repo's fail-closed lookup rule forbids. An
	// unestablished absence stays inconclusive.
	if !stderrors.Is(findErr, errors.New(errors.ErrCodeNotFound, "")) {
		return -1, notFound, ""
	}

	job, cond, ok := d.jobFailedCondition(ctx)
	if !ok {
		return -1, notFound, ""
	}

	detail := strings.TrimSpace(cond.Message)
	if detail == "" {
		detail = cond.Reason
	}

	// Both messages interpolate Job condition text straight from API state, so
	// they are capped like any other termination message. The constant exists
	// precisely because the result flows into ConfigMaps and rendered reports,
	// and the pod-status branch above already bounds its own message the same
	// way — an unbounded Job condition would be the one way around it.
	if cond.Reason == batchv1.JobReasonDeadlineExceeded {
		// The Job controller deletes the pod on deadline expiry, but the
		// container's terminated status (the check's own SIGTERM result) is
		// still readable while the pod terminates, or from the last status the
		// deployer observed. Keep the failed verdict and attach what the check
		// reported instead of discarding it behind a generic message.
		if reported, ok := reportedTermination(termPod()); ok {
			return validatorExitFailed, boundTerminationMsg(fmt.Sprintf(
				"validator Job did not complete within its %s Job deadline (check budget %s) (Job condition Failed/%s: %s); check reported: %s",
				enforcedDeadline(job, d.config.Entry.Timeout), truncateToSeconds(effectiveTimeout(d.config.Entry.Timeout)),
				cond.Reason, detail, reported),
				defaults.ValidatorMaxTerminationMsgBytes), ctrf.FailReasonDeadlineExceeded
		}

		// States the observed fact — no pod remains — rather than naming a
		// cause. ErrCodeNotFound covers a pod deleted by the Job controller on
		// deadline expiry (the dominant case), one never created at all
		// (quota or webhook rejection), and one removed externally; asserting
		// controller deletion would name a false root cause for the other two.
		return validatorExitFailed, boundTerminationMsg(fmt.Sprintf(
			"validator Job did not complete within its %s Job deadline (check budget %s); no pod remains for it, so its logs are unavailable (Job condition Failed/%s: %s)",
			enforcedDeadline(job, d.config.Entry.Timeout), truncateToSeconds(effectiveTimeout(d.config.Entry.Timeout)),
			cond.Reason, detail),
			defaults.ValidatorMaxTerminationMsgBytes), ctrf.FailReasonDeadlineExceeded
	}

	return -1, boundTerminationMsg(fmt.Sprintf("Job %s failed (%s): %s; pod not found: %v",
		d.jobName, cond.Reason, detail, findErr),
		defaults.ValidatorMaxTerminationMsgBytes), ""
}

// reportedTermination returns the exit code and termination message of
// termPod's validator container. ok is false when termPod is nil or its
// validator container has not terminated.
func reportedTermination(termPod *corev1.Pod) (string, bool) {
	if termPod == nil {
		return "", false
	}
	cs, found := pod.ContainerStatus(termPod, ValidatorContainerName)
	if !found || cs.State.Terminated == nil {
		return "", false
	}
	msg := strings.TrimSpace(cs.State.Terminated.Message)
	if msg == "" {
		return fmt.Sprintf("exit code %d with no termination message", cs.State.Terminated.ExitCode), true
	}
	return fmt.Sprintf("exit code %d: %s", cs.State.Terminated.ExitCode, msg), true
}

// terminatedPod returns a pod whose validator container has terminated even if
// getPodForJob skips it because it is being deleted: first from a live List,
// then from the last pod observed while waiting.
//
// The List is bounded by K8sCleanupTimeout for the same reason as
// jobFailedCondition: the inherited context may carry no deadline, and a
// stalled apiserver must not hang the diagnosis this call exists to improve.
func (d *Deployer) terminatedPod(ctx context.Context) *corev1.Pod {
	p, _ := d.terminatedPodLookup(ctx)
	return p
}

// terminatedPodLookup is terminatedPod, and also returns the List error when
// the List failed and no pod was observed while waiting, so the absence of a
// pod is not established. A nil pod with a nil error is a confirmed absence.
func (d *Deployer) terminatedPodLookup(ctx context.Context) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()

	listed, err := pod.GetTerminatedPodForJob(ctx, d.config.Clientset, d.config.Namespace, d.jobName, ValidatorContainerName)
	if err == nil {
		return listed, nil
	}
	if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) || d.lastTerminated != nil {
		return d.lastTerminated, nil
	}
	slog.Debug("failed to list terminated pods for Job", "job", d.jobName, "error", err)
	return nil, err
}

// jobFailedCondition returns the validator Job and its terminal Failed
// condition, if the Job can still be read and carries one. The Job itself is
// returned alongside the condition so callers can report the deadline
// Kubernetes actually enforced (spec.activeDeadlineSeconds) rather than
// re-deriving it. A Get failure (including the
// NotFound left by an already-reaped Job) is reported at DEBUG and yields
// ok=false so the caller falls back to its original message — diagnosis must
// never be blocked on a second API call succeeding.
//
// The read is explicitly bounded: `aicr validate` opts out of a facade-level
// deadline (WithValidationTimeout(0)), so the inherited context may carry none
// at all. Left unbounded, a stalled apiserver would hang result extraction
// indefinitely instead of emitting the very diagnosis this call exists to
// produce. K8sCleanupTimeout is the same short allowance the orchestrator
// already grants the sibling post-mortem capture around HandleTimeout.
func (d *Deployer) jobFailedCondition(ctx context.Context) (*batchv1.Job, batchv1.JobCondition, bool) {
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()

	job, err := d.config.Clientset.BatchV1().Jobs(d.config.Namespace).Get(ctx, d.jobName, metav1.GetOptions{})
	if err != nil {
		slog.Debug("failed to read Job while diagnosing missing pod", "job", d.jobName, "error", err)
		return nil, batchv1.JobCondition{}, false
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return job, c, true
		}
	}
	return nil, batchv1.JobCondition{}, false
}

var sentinelPrefixes = []string{
	ctrf.ExtraLinePrefix, ctrf.ProvenanceLinePrefix, ctrf.ImageLinePrefix, ctrf.PlatformLinePrefix,
	ctrf.ScaleLinePrefix,
}

// sentinels holds the payloads parseSentinels reads from a validator's
// sentinel lines.
type sentinels struct {
	// extra merges the Extra payloads, a later value winning per key. Its
	// ctrf.ExtraKeyResultSchema value is schema, never a later line's. It is
	// nil unless some line parsed to a non-empty object.
	extra map[string]string
	// schema is the ctrf.ExtraKeyResultSchema value of the first Extra line
	// that parsed. A validators.Run that stamps writes that line before the
	// check runs, so output the check relays cannot supply it unless the
	// logs lack the stamp, as for an image that predates it or a log rotated
	// past it. Empty when that line has none.
	schema string
	// nonce is the ctrf.ExtraKeyResultNonce value of that same line, or
	// empty. It is never merged into extra.
	nonce string
	// inputVersion is the ctrf.ExtraKeyInputVersion value of that same line,
	// or empty. It is never merged into extra.
	inputVersion string
	// prov is the last provenance record carrying both digests, or nil.
	prov *ctrf.RuntimeProvenance
	// scale is the last scale record that parsed, sanitized, or nil. It is
	// credited only when scaleNonce is the Job's own nonce.
	scale *ctrf.ScaleResult
	// scaleNonce is the nonce that same line claimed. Empty when no scale
	// line parsed.
	scaleNonce string
	// images holds, in order, every record that passes ctrf.PodImage.Valid.
	images []ctrf.PodImage
	// platform is the platform the validator's platform lines agree on (see
	// ctrf.PlatformLines).
	platform string
}

// processValidatorLogs returns the payloads parsed from the sentinels in logs,
// and the remaining lines as stdout, tail-truncated and length-capped for
// display. Sentinels are parsed from the full logs before truncation, so one
// emitted after more than ValidatorMaxStdoutLines of output survives.
func processValidatorLogs(logs, wantNonce string) (s sentinels, stdout []string) {
	cleaned, s := parseSentinels(logs, wantNonce)
	stdout = filterStdoutLines(
		truncateLogLines(cleaned, defaults.ValidatorMaxStdoutLines),
		defaults.ValidatorMaxStdoutLineLength,
	)
	return s, stdout
}

// parseSentinels returns logs as cleaned, with every ctrf.ExtraLinePrefix,
// ctrf.ProvenanceLinePrefix, ctrf.ImageLinePrefix and ctrf.PlatformLinePrefix
// line removed, and the payloads of those lines. A malformed line is logged
// and skipped without discarding earlier payloads. ctrf.ExtraKeyResultSchema,
// ctrf.ExtraKeyResultNonce and ctrf.ExtraKeyInputVersion are read only from
// the first Extra line that parses, and the last two are dropped from every
// line, as is ctrf.ExtraKeyFailReason, which only the orchestrator records.
func parseSentinels(logs, wantNonce string) (cleaned string, s sentinels) {
	scaleDropped := 0
	if !slices.ContainsFunc(sentinelPrefixes, func(p string) bool { return strings.Contains(logs, p) }) {
		return logs, sentinels{}
	}
	var platforms ctrf.PlatformLines
	sawExtra := false
	lines := strings.Split(logs, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if payload, ok := strings.CutPrefix(line, ctrf.ExtraLinePrefix); ok {
			var parsed map[string]string
			if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
				// Logged, not returned, because the exit code is the verdict.
				slog.Warn("failed to parse validator extra sentinel; dropping", "error", err)
				continue
			}
			if !sawExtra {
				sawExtra, s.schema, s.nonce = true, parsed[ctrf.ExtraKeyResultSchema], parsed[ctrf.ExtraKeyResultNonce]
				s.inputVersion = parsed[ctrf.ExtraKeyInputVersion]
			}
			delete(parsed, ctrf.ExtraKeyResultSchema)
			delete(parsed, ctrf.ExtraKeyResultNonce)
			delete(parsed, ctrf.ExtraKeyInputVersion)
			delete(parsed, ctrf.ExtraKeyFailReason)
			if len(parsed) > 0 {
				if s.extra == nil {
					s.extra = make(map[string]string, len(parsed))
				}
				maps.Copy(s.extra, parsed)
			}
			continue // transport, not human evidence — strip it
		}
		if payload, ok := strings.CutPrefix(line, ctrf.ProvenanceLinePrefix); ok {
			var parsed ctrf.RuntimeProvenance
			if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
				slog.Warn("failed to parse validator provenance sentinel; dropping", "error", err)
			} else if parsed.ShippedDigest != "" && parsed.DerivedDigest != "" {
				s.prov = &parsed
			}
			continue
		}
		if payload, ok := strings.CutPrefix(line, ctrf.ImageLinePrefix); ok {
			var parsed ctrf.PodImage
			switch err := json.Unmarshal([]byte(payload), &parsed); {
			case err != nil:
				slog.Warn("dropping malformed validator image sentinel", "error", err)
			case !parsed.Valid():
				// Quoted and capped, since a relayed line can carry
				// control bytes and any length to the operator's terminal.
				slog.Warn("dropping invalid validator image record",
					"record", strconv.Quote(payload[:min(len(payload), defaults.ValidatorMaxStdoutLineLength)]))
			default:
				s.images = append(s.images, parsed)
			}
			continue
		}
		if payload, ok := strings.CutPrefix(line, ctrf.PlatformLinePrefix); ok {
			platforms.Add(payload)
			continue
		}
		if payload, ok := strings.CutPrefix(line, ctrf.ScaleLinePrefix); ok {
			// Selected by nonce HERE, not after the loop: a line that does
			// not carry the Job's nonce must not displace one that does.
			// Checking only the last line's nonce would let any process
			// whose output a check relays delete the record by printing a
			// well-formed line of its own — a denial channel needing no
			// knowledge of the nonce at all.
			// Warn on the first drop only, and count the rest for one
			// summary below: the number of these lines is the pod's to
			// choose, and a check that relays thousands must not put
			// thousands of lines through the operator's log.
			parsed, nonce, ok := parseScaleSentinel(payload, scaleDropped == 0)
			switch {
			case ok && wantNonce != "" && nonce == wantNonce:
				// Credited here, sanitized after the loop. The pod knows its
				// own nonce, so it chooses how many lines reach this arm;
				// sanitizing each one would put the clamp's warnings through
				// the operator's log once per line, which is the volume the
				// drop path below is careful not to allow.
				s.scale, s.scaleNonce = parsed, nonce
			case ok:
				if scaleDropped == 0 {
					slog.Warn("ignoring scale record without the Job's result nonce")
				}
				scaleDropped++
			default:
				scaleDropped++
			}
			continue
		}
		kept = append(kept, line)
	}
	if scaleDropped > 1 {
		slog.Warn("dropped further uncreditable scale sentinels", "total", scaleDropped)
	}
	// Sanitized once, over the last line the Job credited: what the clamp
	// drops it reports, and it reports it for one record however many the
	// pod printed.
	if s.scale != nil {
		s.scale = sanitizeScaleResult(s.scale)
	}
	s.platform = platforms.Platform()
	if s.schema != "" {
		if s.extra == nil {
			s.extra = make(map[string]string, 1)
		}
		s.extra[ctrf.ExtraKeyResultSchema] = s.schema
	}
	return strings.Join(kept, "\n"), s
}

// HandleTimeout extracts whatever result is available when the orchestrator's
// wait returned an error. Uses a fresh context since the parent may be
// canceled.
//
// waitCause is the error returned by WaitForCompletion. It classifies the
// failure so the rendered TerminationMsg reflects the ACTUAL cause: a genuine
// context-deadline expiry (stdlib DeadlineExceeded or a pkg/errors
// ErrCodeTimeout) renders the "timeout: validator did not complete within
// <configured>" wording, while any other cause (e.g. an infra/unavailable
// error) renders "validation failed: <cause>" so a mid-run infra failure is
// not misreported as the full catalog timeout (see issue #1966). A cause
// carrying ErrCodeCanceled renders as an interrupted run. A nil waitCause is
// treated as a timeout for backward compatibility. When no pod can be read,
// the message says the pod never reached running state only if the lookup
// confirmed none exists; a failed lookup is reported as such.
// When Config.ObserveExecution is set, a bounded " (execution ...)" suffix is
// appended naming what the orchestrator established about whether the
// container ever ran. The wording the paragraphs above pin is unchanged — the
// suffix only follows it — and nothing is appended for a run that did not ask
// for the observation.
func (d *Deployer) HandleTimeout(ctx context.Context, waitCause error) *ctrf.ValidatorResult {
	result := d.handleTimeout(ctx, waitCause)
	if d.config.ObserveExecution {
		obs := d.observationFor(waitCause)
		result.TerminationMsg = appendExecution(result.TerminationMsg,
			ClassifyExecution(d.sawResultStamp, obs), obs)
	}
	return result
}

func (d *Deployer) handleTimeout(ctx context.Context, waitCause error) *ctrf.ValidatorResult {
	result := d.newResult()

	// Try to find the pod
	jobPod, err := d.getPodForJob(ctx)
	if err != nil {
		// A pod already being deleted is skipped by getPodForJob; its
		// terminated container status is still the check's own result.
		jobPod = d.terminatedPod(ctx)
		if jobPod != nil {
			err = nil
		}
	}
	if err != nil {
		result.ExitCode = -1
		waitMsg := waitFailureMessage(waitCause, effectiveTimeout(d.config.Entry.Timeout))
		// Only a confirmed absence says the pod never ran. A failed List is
		// the same lost API connection that usually failed the wait, while
		// the pod may still be running.
		if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
			result.TerminationMsg = waitMsg + " (pod never reached running state)"
		} else {
			result.TerminationMsg = fmt.Sprintf("%s (validator pod could not be read: %v)", waitMsg, err)
		}
		return result
	}

	d.recordValidatorImage(jobPod, result)

	// Check container status from "validator" container first (before fetching logs)
	cs, found := pod.ContainerStatus(jobPod, ValidatorContainerName)
	if !found {
		result.ExitCode = -1
		// Route through waitFailureMessage so an infra/unavailable waitCause is
		// not misreported as the catalog timeout (see issue #1966); keep the
		// container-contract detail as a suffix.
		result.TerminationMsg = fmt.Sprintf("%s (container %q not found - validator package contract)",
			waitFailureMessage(waitCause, effectiveTimeout(d.config.Entry.Timeout)), ValidatorContainerName)
		return result
	}

	if cs.State.Terminated != nil {
		result.ExitCode, result.FromContainer = cs.State.Terminated.ExitCode, true
		result.TerminationMsg = boundTerminationMsg(cs.State.Terminated.Message, defaults.ValidatorMaxTerminationMsgBytes)
		result.StartTime = cs.State.Terminated.StartedAt.Time
		result.CompletionTime = cs.State.Terminated.FinishedAt.Time
		result.Duration = result.CompletionTime.Sub(result.StartTime)
	} else {
		result.ExitCode = -1
		result.TerminationMsg = waitFailureMessage(waitCause, effectiveTimeout(d.config.Entry.Timeout))
	}

	// Read the logs here too: a check that emits coverage counts before
	// hitting the timeout still yields structured evidence, and a container
	// that did finish with exit 0 while the wait failed is credited only from
	// output that was read, as on the normal path.
	stamped := d.captureValidatorOutput(ctx, jobPod.Name, result)
	recordUnexplainedSkip(result, stamped)

	return result
}

// effectiveTimeout mirrors the fallback runPhase applies before waiting: a
// catalog entry with no explicit timeout is waited on for
// defaults.ValidatorDefaultTimeout, so the rendered message must report that
// same effective value rather than a bare "0s".
func effectiveTimeout(configured time.Duration) time.Duration {
	if configured == 0 {
		return defaults.ValidatorDefaultTimeout
	}
	return configured
}

// truncateToSeconds drops d's sub-second component. Both activeDeadlineSeconds
// and AICR_CHECK_TIMEOUT (pkg/validator/v1/job_plan.go) are whole-second int64
// values, so any duration reported alongside them must match that precision —
// otherwise the message names a sub-second component the check was never
// actually granted.
func truncateToSeconds(d time.Duration) time.Duration {
	return time.Duration(int64(d.Seconds())) * time.Second
}

// enforcedDeadline is the deadline Kubernetes actually applied, as opposed to
// the duration the catalog asked for. The authoritative source is the live
// Job's spec.activeDeadlineSeconds — the literal value the Job controller
// enforced — so it is preferred whenever the Job could be read and carries it.
//
// The fallback derives the deadline v1.JobDeadlineFor(effectiveTimeout(configured))
// would have produced, truncated to whole seconds — the same value BuildJobPlan
// renders onto ActiveDeadlineSeconds via int64(JobDeadlineFor(timeout).Seconds()).
// It is unreachable in practice: the only caller, missingPodOutcome, sits behind
// an `if !ok { return -1, notFound }` guard that requires jobFailedCondition to
// have already succeeded, so job is non-nil here only when a live Job was just
// read with ActiveDeadlineSeconds set — both renderers in
// pkg/validator/v1/job_plan.go always set it.
func enforcedDeadline(job *batchv1.Job, configured time.Duration) time.Duration {
	if job != nil && job.Spec.ActiveDeadlineSeconds != nil {
		return time.Duration(*job.Spec.ActiveDeadlineSeconds) * time.Second
	}
	return truncateToSeconds(v1.JobDeadlineFor(effectiveTimeout(configured)))
}

// waitFailureMessage renders the TerminationMsg for a validator whose container
// never terminated. Only a genuine context-deadline expiry is reported as a
// timeout — any other cause (infra/unavailable) is surfaced verbatim so
// diagnosis is not misdirected to the catalog timeout (see issue #1966). A nil
// cause is treated as a timeout for backward compatibility with callers that
// had no error to thread through.
//
// The timeout wording names the actual clock the orchestrator waited on —
// v1.WaitEnvelopeFor, the Job deadline plus the SIGTERM window and delivery
// margin, measured from the Job's start time — not just the catalog budget, so
// the message does not understate how long the operator actually waited.
func waitFailureMessage(cause error, configured time.Duration) string {
	if isCanceledCause(cause) {
		return "canceled: validation run was interrupted before the validator completed"
	}
	if cause == nil || isDeadlineCause(cause) {
		checkBudget := truncateToSeconds(configured)
		envelope := truncateToSeconds(v1.WaitEnvelopeFor(configured))
		return fmt.Sprintf("timeout: validator did not complete within %s (check budget %s + Job deadline headroom, SIGTERM window and wait margin %s)",
			envelope, checkBudget, envelope-checkBudget)
	}
	return fmt.Sprintf("validation failed: %v", cause)
}

// isCanceledCause reports whether cancellation appears anywhere in err's chain,
// as the stdlib sentinel or a StructuredError carrying ErrCodeCanceled. An abort
// landing in WaitForJobTerminal's initial Get or Watch is wrapped as
// ErrCodeInternal, so the outermost code alone would call it a validation
// failure. A deadline expiry carries neither and still renders as a timeout.
func isCanceledCause(err error) bool {
	return stderrors.Is(err, context.Canceled) || stderrors.Is(err, errors.New(errors.ErrCodeCanceled, ""))
}

// isDeadlineCause reports whether err represents a genuine context-deadline
// expiry — either the stdlib context.DeadlineExceeded sentinel or a pkg/errors
// StructuredError carrying ErrCodeTimeout.
func isDeadlineCause(err error) bool {
	if err == nil {
		return false
	}
	if stderrors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return stderrors.Is(err, errors.New(errors.ErrCodeTimeout, ""))
}

// truncateLogLines splits raw log output into lines and returns at most the
// last maxLines lines (tail behavior).
func truncateLogLines(logs string, maxLines int) []string {
	lines := strings.Split(strings.TrimRight(logs, "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}

// filterStdoutLines truncates lines that exceed maxLineLen characters.
// Lines longer than maxLineLen are cut to maxLineLen with a
// "... [truncated N chars]" suffix appended.
func filterStdoutLines(lines []string, maxLineLen int) []string {
	if len(lines) == 0 {
		return lines
	}

	for i, line := range lines {
		if len(line) > maxLineLen {
			dropped := len(line) - maxLineLen
			lines[i] = line[:maxLineLen] + fmt.Sprintf("... [truncated %d chars]", dropped)
		}
	}

	return lines
}

// boundTerminationMsg defensively caps a container termination message at
// maxBytes, appending a truncation suffix that reports the dropped byte count.
// The kubelet already caps the message upstream, but bounding it at the source
// keeps oversized messages out of ConfigMaps and rendered reports regardless.
func boundTerminationMsg(msg string, maxBytes int) string {
	if len(msg) <= maxBytes {
		return msg
	}
	// Trim only a trailing partial rune — a multi-byte rune the cut split — so it
	// is never emitted as an incomplete sequence. Scan back to the final rune's
	// start byte and drop those bytes only when they do NOT form a full rune.
	// utf8.FullRuneInString distinguishes an incomplete sequence (dropped) from a
	// complete-but-invalid byte such as a lone 0xFF (kept): the latter was in the
	// original message, not an artifact of the cut, so it is preserved just like
	// any invalid byte earlier in the readable prefix (see issue #1976).
	head := msg[:maxBytes]
	start := len(head)
	for start > 0 && start > len(head)-utf8.UTFMax {
		start--
		if utf8.RuneStart(head[start]) {
			break
		}
	}
	if start < len(head) && !utf8.FullRuneInString(head[start:]) {
		head = head[:start]
	}
	return head + fmt.Sprintf("... [truncated %d bytes]", len(msg)-len(head))
}

// getPodForJob finds the pod created by the validator Job using the shared
// pod.GetPodForJob helper. Kept as a thin wrapper so existing call sites
// inside this file remain readable.
func (d *Deployer) getPodForJob(ctx context.Context) (*corev1.Pod, error) {
	return pod.GetPodForJob(ctx, d.config.Clientset, d.config.Namespace, d.jobName)
}
