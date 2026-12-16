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
	"log/slog"
	"time"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"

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

	setScaleScenarioInputs(validationInput, scenarios)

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

// setScaleScenarioInputs carries the resolved scenarios into the validation
// input the Jobs mount. Each Job reads the one scenario named by
// v1.ScaleScenarioEnv; they share one ConfigMap because the run writes one,
// and the preflight has already bounded their total size against it.
func setScaleScenarioInputs(validationInput *v1.ValidationInput, scenarios []scaleScenario) {
	if validationInput == nil {
		return
	}
	if validationInput.Catalog == nil {
		validationInput.Catalog = &v1.CatalogInputs{}
	}
	inputs := make([]v1.ScaleScenarioInput, 0, len(scenarios))
	for _, s := range scenarios {
		inputs = append(inputs, v1.ScaleScenarioInput{
			Name:             s.entry.Name,
			Definition:       s.definition,
			DefinitionDigest: s.digest,
		})
	}
	validationInput.Catalog.ScaleScenarios = inputs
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
		exit := v.runValidatorJob(ctx, deployer, entries[i], PhaseScale, builder, validatorJobHooks{
			afterCapture: func(waitErr error, result *ctrf.ValidatorResult) {
				stampScaleResult(result, s, deployer.ExecutionState(waitErr))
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
					v.reclaimScaleLoad(cleanupCtx, clientset, builder, s.entry.Name)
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
	}

	report := builder.Build()
	v.writeCTRFReport(ctx, clientset, PhaseScale, report)
	if ctx.Err() != nil {
		return v.cancelPhase(ctx, clientset, builder, PhaseScale, nil, start)
	}
	status := phaseStatus(report)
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

// scaleDeployer builds the Deployer for one scenario's Job. The plan comes
// from v1.BuildScaleJobPlan rather than the catalog path, and the generic
// scheduling inputs are deliberately not passed: a scale run rejects
// --node-selector and --toleration, and they must not reach the load.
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

// stampScaleRecord writes those four fields onto a record that exists.
func stampScaleRecord(record *ctrf.ScaleResult, s scaleScenario, execution string) {
	record.DefinitionDigest = s.digest
	record.Runner = ctrf.ScaleRunnerIdentity{Type: s.runner.Type}
	record.InterpretationVersion = s.runner.InterpretationVersion
	record.Execution = execution
}
