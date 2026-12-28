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
	"fmt"
	"log/slog"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/job"
	v1 "aicr.run/pkg/validator/v1"
)

// validatorJobHooks lets a caller of runValidatorJob stamp and clean up around
// the shared Job lifecycle without restating it. afterCapture and
// afterTermination are optional, and a nil one is not called. onInterrupt is
// required: it is the only path that finalizes a canceled phase, so a nil one
// panics rather than drop the partial result on the floor.
type validatorJobHooks struct {
	// afterCapture runs on the captured result before it is recorded, within
	// the capture budget. It must not block on cluster work. waitErr is the
	// completion wait's error, nil when the Job finished on its own: whether
	// an observation of the Job still stands depends on why the wait ended,
	// so a hook that reads one needs the cause as well as the result.
	//
	// It is not called when the Job never deployed: that path records a
	// result of its own without a capture. A caller that uses this hook to
	// stamp fields it owns rather than the pod must therefore stamp that
	// result too, or accept an unstamped one in the report.
	afterCapture func(waitErr error, result *ctrf.ValidatorResult)

	// afterTermination runs once the pod is terminal on the uninterrupted
	// path, after the verdict is recorded. waitErr is the completion wait's
	// error, nil when the Job finished on its own, and killed reports that the
	// pod died before the check's own teardown ran. It is not called on the
	// interrupted paths, which have no budget for it, nor when cleanup is
	// disabled, which leaves the Job and its workload standing on purpose.
	afterTermination func(ctx context.Context, waitErr error, killed bool, result *ctrf.ValidatorResult)

	// onInterrupt finalizes the phase once cancellation is observed, within
	// the detached cleanup budget it is given. Callers close over the entries
	// that never ran.
	onInterrupt func(cleanupCtx context.Context) (*PhaseResult, error)
}

// phaseExit carries a phase's partial result out of runValidatorJob. A nil
// phaseExit means the entry finished without cancellation and the caller
// should continue with the next one.
type phaseExit struct {
	result *PhaseResult
	err    error
}

// runValidatorJob deploys one validator Job, waits for it, captures its
// verdict onto builder, and cleans up — including the cancellation, detached
// cleanup budget and pod-grace paths. It returns non-nil once cancellation is
// observed, in which case the caller must return the carried phase result.
//
//nolint:funlen // One Job's sequential lifecycle; splitting it would scatter the cancellation budget.
func (v *Validator) runValidatorJob(
	ctx context.Context,
	deployer *job.Deployer,
	entry catalog.ValidatorEntry,
	phase Phase,
	builder *ctrf.Builder,
	hooks validatorJobHooks,
) *phaseExit {

	slog.Info("running validator", "name", entry.Name, "phase", phase)

	// Deploy
	if deployErr := deployer.DeployJob(ctx); deployErr != nil {
		slog.Warn("failed to deploy validator Job", "name", entry.Name, "error", deployErr)
		builder.AddResult(&ctrf.ValidatorResult{
			Name:           entry.Name,
			Phase:          entry.Phase,
			ExitCode:       -1,
			TerminationMsg: fmt.Sprintf("failed to deploy Job: %v", deployErr),
		})
		if ctx.Err() != nil {
			// An interrupted apply may have persisted the Job before its
			// response was lost. Its run-scoped name is already known.
			cleanupCtx, cleanupCancel := detachedCleanupContext(ctx)
			var deleted time.Time
			if v.Cleanup {
				if cleanupErr := deployer.CleanupJob(cleanupCtx); cleanupErr != nil {
					slog.Warn("failed to cleanup interrupted Job apply", "name", entry.Name, "error", cleanupErr)
				}
				deleted = time.Now()
			}
			partial, cancelErr := hooks.onInterrupt(cleanupCtx)
			if v.Cleanup {
				waitForInterruptedPodTermination(cleanupCtx, deployer, entry.Name, deleted)
			}
			cleanupCancel()
			return &phaseExit{result: partial, err: cancelErr}
		}
		return nil
	}

	// Wait
	timeout := entry.Timeout
	if timeout == 0 {
		timeout = defaults.ValidatorDefaultTimeout
	}

	waitErr := deployer.WaitForCompletion(ctx, timeout)

	// Without cancellation, normal capture and Job deletion keep the
	// caller's context (the CLI leaves it uncapped), and timeout/infra
	// capture keeps its own fresh cleanup window. Once cancellation is
	// observed, capture, deletion and report persistence share that one
	// detached budget, which the interrupted pod wait extends only to
	// cover the pod's SIGTERM grace from Job deletion.
	live := waitErr == nil && ctx.Err() == nil
	captureCtx, captureCancel := ctx, context.CancelFunc(func() {})
	if !live {
		captureCtx, captureCancel = detachedCleanupContext(ctx)
	}
	var result *ctrf.ValidatorResult
	if waitErr != nil {
		// Timeout or infra error — extract what we can.
		// Thread waitErr so the rendered message reflects the ACTUAL cause
		// (infra/unavailable vs a genuine deadline), not always the
		// configured catalog timeout (issue #1966).
		result = deployer.HandleTimeout(captureCtx, waitErr)
		slog.Warn("validator wait failed", "name", entry.Name, "phase", phase, "runID", v.RunID, "error", waitErr)
	} else {
		// Normal completion — extract exit code, termination msg, stdout
		result = deployer.ExtractResult(captureCtx)
	}
	if live && ctx.Err() != nil {
		// Cancellation may have cut the live capture short; repeat it
		// within the detached budget rather than lose the verdict.
		live = false
		captureCtx, captureCancel = detachedCleanupContext(ctx)
		result = deployer.ExtractResult(captureCtx)
	}
	// A Job that ended Failed because its pod was killed (OOM, lost
	// node, eviction) skipped the check's own teardown just as an
	// abandoned one did. Classified only under the conditions afterTermination
	// itself runs under, because that hook is what reaps; a pod whose fate is
	// unknown is not reaped, since the reap deletes.
	var killed bool
	if waitErr == nil && v.Cleanup && ctx.Err() == nil && !v1.RetainsWorkloadNamespace(entry) {
		var killedErr error
		if killed, killedErr = deployer.KilledBeforeTeardown(); killedErr != nil {
			slog.Warn("leaving workload namespaces of failed validator: could not tell whether its pod was killed",
				"name", entry.Name, "runID", v.RunID, "error", killedErr)
		}
	}
	if hooks.afterCapture != nil {
		hooks.afterCapture(waitErr, result)
	}

	builder.AddResult(result)
	slog.Info("validator completed", "name", entry.Name, "status", result.CTRFStatus())

	// Surface per-check summary lines to the CLI's own output. The preceding
	// "validator completed" line already names the validator, so echoed
	// summaries are emitted without a redundant key.
	for _, summary := range extractResultSummaries(result.Stdout) {
		slog.Info(summary)
	}

	// Cleanup Job
	var deleted time.Time
	if v.Cleanup {
		cleanupErr := deployer.CleanupJob(captureCtx)
		if live && ctx.Err() != nil {
			// Cancellation may have cut the live delete short.
			live = false
			captureCtx, captureCancel = detachedCleanupContext(ctx)
			cleanupErr = deployer.CleanupJob(captureCtx)
		}
		if cleanupErr != nil {
			slog.Warn("failed to cleanup Job", "name", entry.Name, "error", cleanupErr)
		}
		deleted = time.Now()
	}

	if ctx.Err() != nil {
		if live {
			captureCtx, captureCancel = detachedCleanupContext(ctx)
		}
		partial, cancelErr := hooks.onInterrupt(captureCtx)
		if v.Cleanup {
			waitForInterruptedPodTermination(captureCtx, deployer, entry.Name, deleted)
		}
		captureCancel()
		return &phaseExit{result: partial, err: cancelErr}
	}
	captureCancel()

	if v.Cleanup {
		termCtx, termCancel := context.WithTimeout(ctx, defaults.K8sPodTerminationWaitTimeout)
		if termErr := deployer.WaitForPodTermination(termCtx); termErr != nil {
			slog.Warn("failed to wait for pod termination", "name", entry.Name, "error", termErr)
		}
		termCancel()
	}

	if v.Cleanup && ctx.Err() == nil && hooks.afterTermination != nil {
		hooks.afterTermination(ctx, waitErr, killed, result)
	}

	if ctx.Err() != nil {
		// Cancellation can interrupt the normal termination watch after
		// capture's budget ended. Persist first, then resume the known
		// pod wait within the same fresh phase budget, extended only to
		// cover the pod's grace from the earlier Job deletion.
		cleanupCtx, cleanupCancel := detachedCleanupContext(ctx)
		partial, cancelErr := hooks.onInterrupt(cleanupCtx)
		if v.Cleanup {
			waitForInterruptedPodTermination(cleanupCtx, deployer, entry.Name, deleted)
		}
		cleanupCancel()
		return &phaseExit{result: partial, err: cancelErr}
	}

	return nil
}
