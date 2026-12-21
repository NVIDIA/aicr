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

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/job"
	v1 "aicr.run/pkg/validator/v1"
)

// runScale prepares the cluster for a live scale run and runs every resolved
// scenario. The scenarios are already resolved, printed and bounded: nothing
// below may reject one, so an operator who saw the plan block sees the run it
// described.
//
// It returns the phase result even alongside an error, because an interrupted
// run's partial report is the only record of what it did to the cluster.
func (v *Validator) runScale(
	ctx context.Context,
	scenarios []scaleScenario,
	validationInput *v1.ValidationInput,
) (result *PhaseResult, err error) {

	validationInput = withScaleScenarioInputs(validationInput, scenarios)

	// mountSnapshot is false: BuildScaleJobPlan mounts no snapshot, so
	// writing one would leave a per-run ConfigMap nothing reads.
	cs, err := v.prepareCluster(ctx, validationInput, nil, false)
	if err != nil {
		return nil, err
	}
	defer close(cs.stopCh)
	//nolint:contextcheck // deferClusterCleanup uses a fresh context: parent may be canceled
	defer func() {
		err = v.clusterCleanupError(err, v.deferClusterCleanup(cs.clientset))
	}()

	return v.runScalePhase(ctx, cs.clientset, cs.factory, scenarios)
}

// withScaleScenarioInputs carries the resolved scenarios into the validation
// input the Jobs mount. Each Job reads the one scenario named by
// v1.ScaleScenarioEnv; they share one ConfigMap because the run writes one,
// and the preflight has already bounded their total size against it.
// It copies rather than stamping the caller's input: the input is the
// caller's, a scale-only run is the one phase that writes scenarios into it,
// and a caller that reuses the same input for a later run would otherwise
// find them already there.
func withScaleScenarioInputs(validationInput *v1.ValidationInput, scenarios []scaleScenario) *v1.ValidationInput {
	if validationInput == nil {
		return nil
	}
	inputs := make([]v1.ScaleScenarioInput, 0, len(scenarios))
	for _, s := range scenarios {
		inputs = append(inputs, v1.ScaleScenarioInput{
			Name:             s.entry.Name,
			Definition:       s.definition,
			DefinitionDigest: s.digest,
		})
	}
	out := *validationInput
	catalogInputs := v1.CatalogInputs{}
	if validationInput.Catalog != nil {
		catalogInputs = *validationInput.Catalog
	}
	catalogInputs.ScaleScenarios = inputs
	out.Catalog = &catalogInputs
	return &out
}

// runScalePhase runs one validator Job per scenario, serially, in recipe
// order, reusing the shared Job lifecycle (runValidatorJob) so cancellation,
// the detached cleanup budget and the pod-grace wait stay in one place.
//
// Serial execution is not an efficiency trade-off deferred for later: two
// scenarios applying load at once measure each other, and a disruption issued
// during another scenario's observation window invalidates both.
func (v *Validator) runScalePhase(
	ctx context.Context,
	clientset kubernetes.Interface,
	factory informers.SharedInformerFactory,
	scenarios []scaleScenario,
) (*PhaseResult, error) {

	start := time.Now()
	builder := ctrf.NewBuilder("aicr", v.Version, string(PhaseScale))
	builder.SetEnvironment(v.scaleEnvironment())

	entries := make([]catalog.ValidatorEntry, 0, len(scenarios))
	for _, s := range scenarios {
		entries = append(entries, v1.ScaleJobEntry(s.entry, s.image))
	}

	for i, s := range scenarios {
		select {
		case <-ctx.Done():
			return v.cancelPhase(ctx, clientset, builder, PhaseScale, entries[i:], start)
		default:
		}

		deployer := v.scaleDeployer(clientset, factory, s)
		notRun := entries[i+1:]
		// afterCapture runs on every path past a successful deploy, the
		// failing ones included. runValidatorJob returning without it, and
		// without an exit, is the one case where the Job may be live and
		// unaccounted for: an apply whose response was lost after the
		// apiserver had written it.
		deployed := false
		exit := v.runValidatorJob(ctx, deployer, entries[i], PhaseScale, builder, validatorJobHooks{
			afterCapture: func(waitErr error, result *ctrf.ValidatorResult) {
				deployed = true
				emitted := result.Scale != nil
				stampScaleResult(result, s, deployer.ExecutionState(waitErr))
				requireScaleRecord(result, emitted, len(s.entry.PassConditions))
			},
			// Unlike a performance check, which cleans up after itself and is
			// swept only when abandoned, a scale scenario's load outlives its
			// pod by design: the pod's own deletion is best-effort inside its
			// termination grace, and the inventory taken here is what the
			// result reports. So this runs after every scenario, not only a
			// failed one, and neither the wait's error nor a killed pod
			// changes that: both say the load is more likely to be left, not
			// less.
			afterTermination: func(ctx context.Context, _ error, _ bool, result *ctrf.ValidatorResult) {
				v.reclaimScaleLoad(ctx, clientset, builder, s.entry.Name)
			},
			onInterrupt: func(cleanupCtx context.Context) (*PhaseResult, error) {
				// Within the same detached budget the Job deletion used: an
				// interrupted run still owes the operator a reading of what
				// its load left behind, and "pending" is a true reading.
				// Stamped here as well as after the loop: an interrupted run
				// never reaches that code, and a scenario cut short is where
				// "the claim was not evaluated" most needs saying.
				builder.EditScaleRecord(s.entry.Name, string(PhaseScale), func(record *ctrf.ScaleResult) {
					if record.DefinitionDigest == "" {
						stampScaleRecord(record, s, deployer.ExecutionState(nil))
					}
				})
				if v.Cleanup {
					// The runner is still inside its termination grace at
					// this point: runValidatorJob deletes the Job, calls
					// this, and waits for the pod afterwards. An inventory
					// taken while the runner is still creating objects can
					// miss load it has not finished applying and report a
					// clean reading of a namespace that is about to hold
					// more. Waiting first is what makes the reading a
					// reading; when it cannot be confirmed, the state says
					// so rather than claiming nothing was left.
					gone := awaitRunnerGone(cleanupCtx, deployer, s.entry.Name)
					// A budget of its own, because the wait above took one:
					// it may run for the runner's whole termination grace,
					// which outlasts cleanupCtx, and a reclaim handed a dead
					// context deletes nothing. That is the one outcome an
					// interrupted destructive run must not have.
					reclaimCtx, cancelReclaim := detachedCleanupContext(ctx)
					v.reclaimScaleLoad(reclaimCtx, clientset, builder, s.entry.Name)
					cancelReclaim()
					if !gone {
						// The deletion still ran: leaving the load behind
						// would be the worse failure. What cannot stand is
						// the reading, so only that is downgraded.
						builder.SetScaleCleanup(s.entry.Name, string(PhaseScale), ctrf.ScaleCleanupUnreadable, nil)
						builder.AppendMessage(s.entry.Name, string(PhaseScale),
							"scale load cleanup: "+ctrf.ScaleCleanupUnreadable+
								": the runner was still terminating when its load was counted, so the inventory "+
								"cannot account for load it had not finished applying")
					}
				} else {
					// --no-cleanup means leave it for a person to look at,
					// and an interrupted destructive run is where that
					// matters most. Gated here as afterTermination is gated,
					// so the two paths make the same promise.
					builder.EditScaleRecord(s.entry.Name, string(PhaseScale), func(record *ctrf.ScaleResult) {
						record.Cleanup = ctrf.ScaleCleanupUnreadable
					})
					builder.AppendMessage(s.entry.Name, string(PhaseScale),
						"scale load cleanup: "+ctrf.ScaleCleanupUnreadable+
							": cleanup is disabled, so the orchestrator took no inventory of what the load left behind")
				}
				// A fresh budget for the report: reclaiming a namespace full
				// of generated objects can consume the whole cleanup budget,
				// and the persisted report is what an interrupted destructive
				// run leaves an operator to read.
				reportCtx, cancelReport := detachedCleanupContext(ctx)
				defer cancelReport()
				return v.interruptedPhase(ctx, reportCtx, clientset, builder, PhaseScale, notRun, start)
			},
		})
		if exit != nil {
			return exit.result, exit.err
		}
		// A Job that never deployed produced no capture, so afterCapture did
		// not run and the scenario would carry no digest, runner or execution
		// state -- the three fields that say a claim was not evaluated.
		builder.EditScaleRecord(s.entry.Name, string(PhaseScale), func(record *ctrf.ScaleResult) {
			if record.DefinitionDigest == "" {
				stampScaleRecord(record, s, deployer.ExecutionState(nil))
			}
			// Cleanup is omitempty, so an unset state is absent from the
			// report rather than visibly unknown. A Job whose apply failed
			// may still have persisted, so its load may exist and nothing
			// read for it.
			if record.Cleanup == "" {
				record.Cleanup = ctrf.ScaleCleanupUnreadable
			}
		})
		if !v.Cleanup {
			// afterTermination is gated on Cleanup, so no inventory was
			// taken. Not knowing is the one thing a cleanup state must never
			// report as nothing, and the pod's own account is not the
			// orchestrator's reading -- but the names it reported are the
			// only enumeration of what remains, so they are kept.
			builder.EditScaleRecord(s.entry.Name, string(PhaseScale), func(record *ctrf.ScaleResult) {
				record.Cleanup = ctrf.ScaleCleanupUnreadable
			})
			builder.AppendMessage(s.entry.Name, string(PhaseScale),
				"scale load cleanup: "+ctrf.ScaleCleanupUnreadable+
					": cleanup is disabled, so the orchestrator took no inventory of what the load left behind")
		}
		// JobName is set before the apply and stays empty when planning
		// failed, so it separates an apply that may have persisted from a
		// Job that was never named. Only the first leaves anything behind.
		if !deployed && deployer.JobName() != "" {
			// The apply failed, but it may have persisted first, so a
			// runner may be applying load right now. Scenarios run one
			// after another because two applying load at once measure each
			// other, and that invariant is not something the next scenario
			// can re-establish. Stop, delete what may be there, and leave
			// the rest unrun rather than measure through it.
			return v.abandonScalePhase(ctx, clientset, builder, deployer, s, notRun, start)
		}
	}

	report := builder.Build()
	// Checked before the write, not after: cancelPhase writes the report
	// again under a budget of its own, so writing here first would warn
	// about a failure that is about to be handled.
	if ctx.Err() != nil {
		return v.cancelPhase(ctx, clientset, builder, PhaseScale, nil, start)
	}
	v.writeCTRFReport(ctx, clientset, PhaseScale, report)
	status := scalePhaseStatus(report)
	duration := time.Since(start)
	slog.Info("phase completed",
		"phase", PhaseScale,
		"status", status,
		"validators", report.Results.Summary.Tests,
		"passed", report.Results.Summary.Passed,
		"failed", report.Results.Summary.Failed,
		"skipped", report.Results.Summary.Skipped,
		"duration", duration)

	return &PhaseResult{Phase: PhaseScale, Status: status, Report: report, Duration: duration}, nil
}

// abandonScalePhase ends the phase after a Job apply that failed without
// being interrupted.
//
// The result is already recorded and already failing; what is owed is the
// cluster. An apply can fail after the apiserver wrote the Job, so the
// deletion is attempted rather than assumed unnecessary, and the scenario's
// load is reclaimed for the same reason. The scenarios after this one are
// reported not run, because running them beside a runner that may be live
// would measure a cluster two scenarios were disrupting.
func (v *Validator) abandonScalePhase(
	ctx context.Context,
	clientset kubernetes.Interface,
	builder *ctrf.Builder,
	deployer *job.Deployer,
	s scaleScenario,
	notRun []catalog.ValidatorEntry,
	start time.Time,
) (*PhaseResult, error) {

	cleanupCtx, cancel := detachedCleanupContext(ctx)
	defer cancel()
	if v.Cleanup {
		if err := deployer.CleanupJob(cleanupCtx); err != nil {
			slog.Warn("failed to delete the Job of a scale scenario whose apply failed",
				"check", s.entry.Name, "error", err)
		}
		v.reclaimScaleLoad(cleanupCtx, clientset, builder, s.entry.Name)
		// The deletion stands; the reading does not. A Job that persisted
		// after a failed apply may be applying load at this moment, so an
		// inventory that found nothing has not established that nothing is
		// there — it has established that nothing was there yet.
		builder.SetScaleCleanup(s.entry.Name, string(PhaseScale), ctrf.ScaleCleanupUnreadable, nil)
		builder.AppendMessage(s.entry.Name, string(PhaseScale),
			"scale load cleanup: "+ctrf.ScaleCleanupUnreadable+
				": the Job apply failed and may still have persisted, so no inventory taken now can "+
				"account for load a runner has not applied yet")
	}
	for _, entry := range notRun {
		builder.AddSkipped(entry.Name, entry.Phase,
			"not run: an earlier scale scenario's Job could not be applied, and scenarios run one at a time")
	}
	report := builder.Build()
	// A fresh budget for the report, as the interrupt path takes: reclaiming
	// a namespace full of generated objects can consume the whole cleanup
	// budget, and the report is the only record of what the run did.
	reportCtx, cancelReport := detachedCleanupContext(ctx)
	defer cancelReport()
	v.writeCTRFReport(reportCtx, clientset, PhaseScale, report)
	return &PhaseResult{
		Phase:    PhaseScale,
		Status:   scalePhaseStatus(report),
		Report:   report,
		Duration: time.Since(start),
	}, nil
}

// awaitRunnerGone waits for the scenario's runner pod to terminate and
// reports whether it did.
//
// A scale load inventory is only as true as the moment it is taken. The
// runner creates the load, so one taken while it is still running describes
// a namespace that is still filling. The caller reclaims either way — load
// left behind is worse than a reading that admits what it does not know —
// and reports an unreadable state when this returns false.
//
// The wait takes a budget of its own rather than the caller's: a detached
// cleanup budget is K8sCleanupTimeout, and the runner is entitled to
// ValidatorTerminationGracePeriod, which is longer. parent is read for its
// values only, so an already-canceled one still gets its full wait.
//
// Detaching does not give the caller its own budget back. This waits in wall
// time, and a caller on a K8sCleanupTimeout budget has none of it left
// afterwards, so a caller that goes on to touch the cluster must take a
// fresh budget rather than reuse the one it passed in.
func awaitRunnerGone(parent context.Context, deployer *job.Deployer, name string) bool {
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(parent),
		defaults.ValidatorTerminationGracePeriod+defaults.ValidatorTerminationWaitMargin)
	defer cancel()
	if err := deployer.WaitForPodTermination(waitCtx); err != nil {
		slog.Warn("could not confirm the scale runner had terminated before taking its load inventory",
			"check", name, "error", err)
		return false
	}
	return true
}

// scalePhaseStatus derives the scale phase's status from its report.
//
// It differs from phaseStatus in one case: a run in which every scenario
// skipped is reported as skipped, not passed. The shared helper reads an
// absence of failures as a pass, which is the right reading for a phase
// whose checks each assert something about the cluster as it stands. A scale
// scenario asserts that the cluster survives a disruption, so a run that
// evaluated none of them has not learned that and must not say it did. The
// --no-cluster path already reports exactly this case as skipped.
func scalePhaseStatus(report *ctrf.Report) string {
	summary := report.Results.Summary
	if summary.Failed == 0 && summary.Other == 0 && summary.Passed == 0 && summary.Skipped > 0 {
		return ctrf.StatusSkipped
	}
	return phaseStatus(report)
}

// scaleDeployer builds the Deployer for one scenario's Job. The plan comes
// from v1.BuildScaleJobPlan rather than the catalog path, and the generic
// scheduling inputs are deliberately not passed. The CLI rejects both
// --node-selector and --toleration for a scale run; the SDK preflight can
// only reject the selector, because New defaults the tolerations to
// tolerate-all, so they are dropped here instead. Neither must reach the
// load.
func (v *Validator) scaleDeployer(
	clientset kubernetes.Interface,
	factory informers.SharedInformerFactory,
	s scaleScenario,
) *job.Deployer {

	entry := v1.ScaleJobEntry(s.entry, s.image)
	cfg := job.Config{
		Clientset:          clientset,
		Factory:            factory,
		Namespace:          v.Namespace,
		RunID:              v.RunID,
		ServiceAccountName: v.ServiceAccountName,
		Entry:              entry,
		CLIVersion:         v.Version,
		CLICommit:          v.Commit,
		ImagePullSecrets:   v.ImagePullSecrets,
		// A scale result records whether the runner ever began, and tells
		// "never started" apart from "unknown" (ADR-033). That distinction is
		// what the second pod observation exists for.
		ObserveExecution: true,
	}
	cfg.Plan = func() (v1.JobPlan, error) {
		return v1.BuildScaleJobPlan(s.entry, v1.ScaleJobOptions{
			Image:                 s.image,
			RunID:                 v.RunID,
			Namespace:             v.Namespace,
			ServiceAccount:        scaleServiceAccount(v.ServiceAccountName, v.RunID),
			Version:               v.Version,
			Commit:                v.Commit,
			ImagePullSecrets:      v.ImagePullSecrets,
			RunnerNodeSelector:    v.ScaleRunnerNodeSelector,
			ImageRegistryOverride: v.ImageRegistryOverride,
			ImageTagOverride:      v.ImageTagOverride,
		})
	}
	return job.NewDeployer(cfg)
}

// scaleServiceAccount mirrors the deployer's own resolution: an
// administrator-provisioned ServiceAccount when one was named, else the
// per-run one EnsureRBAC created. The plan carries the name, so it is
// resolved here rather than left to the renderer.
func scaleServiceAccount(configured, runID string) string {
	if configured != "" {
		return configured
	}
	return job.ServiceAccountName(runID)
}

// stampScaleResult writes the four orchestrator-owned fields onto the record
// the pod emitted, creating one when it emitted none.
//
// The record must exist even then: a scenario whose pod never started still
// has a definition digest, a runner identity and an execution state, and
// those three are exactly what says the claim was not evaluated. Dropping the
// record for the runs that failed would leave evidence only where it was
// least needed.
func stampScaleResult(result *ctrf.ValidatorResult, s scaleScenario, execution string) {
	if result.Scale == nil {
		result.Scale = &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupUnreadable}
	}
	stampScaleRecord(result.Scale, s, execution)
}

// requireScaleRecord withholds a passing verdict from a scenario whose pod
// emitted no scale record.
//
// A scale check's exit code says the runner thought the conditions held. The
// record is what says over what: the window, the load it applied, the
// disruption it issued and each condition it read. Without it the report
// carries a passing scale claim backed by nothing, and the record
// stampScaleResult synthesizes holds only what the orchestrator already
// knew. The sentinel can go missing for reasons the exit code cannot show —
// a payload over the size bound, a line that did not decode, a missing or
// wrong nonce — and each of those is a result that was not read, not a
// cluster that held.
//
// A verdict that already failed is left alone: it has its own reason, and
// the missing record is a symptom of it.
func requireScaleRecord(result *ctrf.ValidatorResult, emitted bool, declaredConditions int) {
	if !result.FromContainer || result.CTRFStatus() != ctrf.StatusPassed {
		return
	}
	switch {
	case !emitted:
		result.ExitCode = -1
		result.TerminationMsg = "the scenario's runner exited passing but emitted no scale record, so there is " +
			"nothing to say which window, load, disruption or condition its verdict was reached over; " +
			"the passed verdict is withheld"
	case len(result.Scale.Conditions) != declaredConditions:
		// A record that exists is not yet a record that says anything. The
		// runner reports one result per declared condition, so any other
		// count is a record that did not evaluate the claim it is offered
		// as evidence for — and an empty one, which a well-formed sentinel
		// carrying {} produces, would otherwise be credited in full.
		result.ExitCode = -1
		result.TerminationMsg = fmt.Sprintf(
			"the scenario's runner exited passing but reported %d of the %d conditions its scenario declares, "+
				"so its record does not cover the claim; the passed verdict is withheld",
			len(result.Scale.Conditions), declaredConditions)
	}
}

// stampScaleRecord writes those four fields onto a record that exists.
func stampScaleRecord(record *ctrf.ScaleResult, s scaleScenario, execution string) {
	record.DefinitionDigest = s.digest
	record.Runner = ctrf.ScaleRunnerIdentity{Type: s.runner.Type}
	record.InterpretationVersion = s.runner.InterpretationVersion
	record.Execution = execution
}
