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

// scale is the validator container for the scale phase (ADR-033). The first
// argument selects the load runner, not a check name: one scale scenario is
// one Job, and the scenario the Job runs is named by AICR_SCALE_SCENARIO.
//
// Usage:
//
//	scale kube-burner
//
// The image ships the pinned load generator beside this binary. What reaches
// that generator is rendered here, from the scenario's own declaration, and
// never passed through: see kubeburner.go for the restrictions that rendering
// enforces.
//
// The check runs without a cluster snapshot. Capture at scale is blocked on
// https://github.com/NVIDIA/aicr/issues/3253, so the orchestrator mounts none
// and validators.LoadContext leaves Context.Snapshot nil.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// scenarioEnv names the scale scenario this Job runs. The orchestrator sets
// it per Job: the runner type is the argument, so without this the container
// would know how to apply load but not which load. It is the orchestrator's
// own constant, so the two ends of the contract cannot drift apart.
const scenarioEnv = v1.ScaleScenarioEnv

// runIDEnv carries the orchestrator's run ID, which names the load
// namespaces this check creates and is what `aicr sweep` reconstructs them
// from.
const runIDEnv = "AICR_RUN_ID"

func main() {
	validators.Run(scaleRunners())
}

// scaleRunners maps each load runner this image ships to its entry point.
// The keys are v1.ScaleRunnerTypes values, and the orchestrator passes the
// scenario's runner.type as the first argument, so a scenario naming a runner
// this image does not ship exits as an unknown check rather than running the
// wrong one.
func scaleRunners() map[string]validators.CheckFunc {
	return map[string]validators.CheckFunc{
		v1.ScaleRunnerKubeBurner: runKubeBurner,
	}
}

// loadScenario reads the effective definition of the named scenario. It is a
// variable so tests drive a scenario without a validation input, and so the
// change that teaches the orchestrator to carry scenarios replaces one
// function rather than the check.
var loadScenario = scenarioFromInput

// scenarioFromInput returns the definition of the named scenario from the
// validation input the orchestrator mounted.
//
// It fails closed on everything: an input too old to carry scenarios, one
// that carries no scenario of this name, and one whose definition does not
// digest to the value recorded beside it. The definition is what says which
// objects the run may create and which workloads it may restart, so the pod
// refuses rather than falls back — there is nothing to fall back to that
// would not be invented.
//
// Errors:
//   - ErrCodeInvalidRequest for each of the three above.
//   - ErrCodeInternal when the definition cannot be serialized to digest.
func scenarioFromInput(c *validators.Context, name string) (v1.ScaleDefinition, error) {
	return v1.RequireScaleScenario(c.ValidationInput, name)
}

// observeAfterActions keeps the observers running for the window the
// scenario declared, so the effect of its disruptive actions has time to
// arrive before the conditions are read.
//
// A patch returns when the apiserver accepts it, not when the controller has
// acted on it. Reading the observations straight afterwards would close the
// measurement window before the first pod had even been deleted, and every
// condition about the disruption would be evaluated over a period in which
// it had not yet happened. ScaleEntry.Validate requires a positive window of
// any scenario that declares an action, so there is no silent zero here.
//
// A window the check's context ends early is a failure, not a short wait.
// The observers are in-memory counters that no context cancels, so they go
// on reporting a complete observation of a period that stopped before the
// effect arrived: "0 restarts" from a run that stopped watching one second
// after issuing the restart reads exactly like a cluster that held. The
// error is what keeps that from being reported as a pass.
//
// The records are taken as an argument rather than read from r.result,
// which the replacement observers do not fill until the window has closed.
//
// Errors:
//   - ErrCodeTimeout when the window did not run its course.
func (r *scaleRun) observeAfterActions(actions []ctrf.ScaleActionResult) error {
	window := r.def.Entry.ObservationWindow
	if window <= 0 || !issuedAny(actions) {
		return nil
	}
	slog.Info("watching for the effect of the disruptive actions", "window", window)
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-r.ctx.Ctx.Done():
		return errors.WrapCtxErr(r.ctx.Ctx.Err(), errors.ErrCodeTimeout,
			"the "+window.String()+" observation window was cut short, so the conditions would cover "+
				"a period that ended before the disruption they were declared to watch for")
	}
}

// targetsMatchActions checks the resolved targets against the actions they
// were resolved from.
//
// Entry.Validate covers the entry. It cannot cover Targets, which is a peer
// field the orchestrator fills in, and the two are what decide between them
// whether a disruption happens: issueActions walks Targets, so a definition
// whose Targets were emptied or truncated disrupts less than its entry
// declares, waits out no observation window for what it did not do, and
// reaches the conditions with a cluster that was never touched. That reads
// as a pass. The digest binds both fields, so a mismatch here is a
// definition that changed after it was resolved.
//
// Errors:
//   - ErrCodeInvalidRequest when a target is missing, extra, or names
//     something other than the action in its position.
func targetsMatchActions(def v1.ScaleDefinition) error {
	actions := def.Entry.DisruptiveActions
	if len(def.Targets) != len(actions) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the definition resolves %d disruptive targets for %d declared actions: "+
				"the run would disrupt something other than what the scenario declares",
			len(def.Targets), len(actions)))
	}
	for i, action := range actions {
		declared, err := v1.ParseScaleTarget(action.Target)
		if err != nil {
			return err
		}
		got := def.Targets[i]
		if got.Operation != action.Operation || got.ComponentRef != declared.ComponentRef ||
			got.Kind != declared.Kind || got.Name != declared.Name {

			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"resolved target %d is %s %s/%s/%s, but disruptiveActions[%d] declares %s %s",
				i, got.Operation, got.ComponentRef, got.Kind, got.Name, i, action.Operation, action.Target))
		}
	}
	return nil
}

// issuedAny reports whether at least one disruptive action reached the
// apiserver. Nothing was disrupted when none did, so there is no effect for
// a window to wait on.
func issuedAny(actions []ctrf.ScaleActionResult) bool {
	for _, a := range actions {
		if a.IssuedAt != "" {
			return true
		}
	}
	return false
}

// unissuedActionsError reports the declared disruptive actions that never
// reached the cluster.
//
// issueActions records every target, issued or not, and logs a refusal or an
// apiserver error without stopping the run. That leaves the conditions to be
// evaluated over a cluster this run disrupted less than the scenario
// declared, or — when every action was refused, which one missing RBAC rule
// or one renamed workload is enough to cause — not at all. An undisrupted
// cluster reports no restarts and no OOM kills, so the usual conditions are
// all met and the scenario passes for a disruption that never happened.
//
// This is the issue-time half of what targetsMatchActions covers at
// definition time, and it fails the same way: closed.
//
// Errors:
//   - ErrCodeInternal when a declared action carries no issue time.
func unissuedActionsError(actions []ctrf.ScaleActionResult) error {
	unissued := make([]string, 0, len(actions))
	for _, a := range actions {
		if a.IssuedAt == "" {
			unissued = append(unissued, a.Operation+" "+a.Target)
		}
	}
	if len(unissued) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInternal,
		fmt.Sprintf("%d of %d disruptive actions were never issued (%s), so the conditions would cover a "+
			"cluster this run disrupted less than the scenario declared",
			len(unissued), len(actions), strings.Join(unissued, ", ")))
}

// runKubeBurner runs one scale scenario with the kube-burner load generator.
//
// It emits the scenario's ctrf.ScaleResult on every path that reaches a
// cluster, including the failing ones: what the run created, observed and
// left behind is what the orchestrator needs most when the verdict is not a
// pass. The orchestrator owns the definition digest, the runner identity, the
// interpretation version and the execution state and strips them from this
// record, so nothing here sets them.
//
// Errors:
//   - ErrCodeInvalidRequest when the Job carries no scenario name, or the
//     scenario's runner configuration breaks one of the runner restrictions.
//   - A validators.Skip error when a declared prerequisite is unmet: the
//     claim was never evaluated, so the cluster has not disproved it.
//   - ErrCodeInternal when the load, the observers or the runner fail.
func runKubeBurner(c *validators.Context) error {
	name := strings.TrimSpace(os.Getenv(scenarioEnv))
	if name == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"no scale scenario named: the orchestrator sets "+scenarioEnv+" on every scale Job")
	}
	def, err := loadScenario(c, name)
	if err != nil {
		return err
	}
	if def.Entry.Name != name {
		return errors.New(errors.ErrCodeInvalidRequest,
			"the scenario definition is for "+def.Entry.Name+", not the "+name+" this Job was given")
	}
	// The definition is input. The catalog validates it before a run is
	// planned, but the pod is what creates objects and restarts workloads,
	// so it checks for itself rather than trusting the sender: the gates
	// further down reason about a well-formed entry.
	if invalid := def.Entry.Validate(); invalid != nil {
		return invalid
	}
	if mismatch := targetsMatchActions(def); mismatch != nil {
		return mismatch
	}
	if len(def.Entry.PassConditions) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"the scenario declares no pass condition, so nothing it could observe would make it pass")
	}
	run, err := newScaleRun(c, def)
	if err != nil {
		return err
	}
	result, runErr := run.execute()
	if emitErr := validators.EmitScaleResult(result); emitErr != nil {
		slog.Error("failed to emit the scale result", "error", emitErr, "scenario", name)
		if runErr == nil {
			return emitErr
		}
	}
	return runErr
}

// scaleRun is one scenario's execution: what it was asked to do, what it
// created, and what it observed.
type scaleRun struct {
	ctx *validators.Context
	def v1.ScaleDefinition

	// runID and token own the load namespaces. runID comes from the
	// orchestrator and is what the sweeper reconstructs the name from; token
	// is drawn here, 128 random bits, and is only the server-side selector
	// that makes the namespace visible to the sweeper at all.
	runID string
	token string

	// namespace is the one namespace this scenario's load lives in. A job
	// that iterates per namespace extends it with its iteration index, which
	// v1.IsScaleLoadNamespace accepts and the sweeper therefore reclaims.
	namespace string

	// measurements holds what the load generator reported, read back after
	// it exits and looked up by every runnerMeasurement observation.
	measurements runnerMeasurements

	// result accumulates the pod-owned half of the scenario's record.
	result *ctrf.ScaleResult

	// owns reports that ensureNamespace created the load namespace, or found
	// one this run had already created. Nothing deletes a namespace while it
	// is false. The derived name alone is NOT ownership: the whole reason
	// ensureNamespace reads the labels is that a name can collide with a
	// namespace somebody else made, and deleting that is unrecoverable.
	owns bool
}

// newScaleRun prepares the run: it resolves the run ID, draws the ownership
// token and derives the load namespace.
//
// Errors:
//   - ErrCodeInvalidRequest when the Job carries no run ID. The namespace
//     name is derived from it, and a load namespace no sweeper can
//     reconstruct is load nothing can reclaim.
//   - ErrCodeInternal when the ownership token cannot be drawn.
func newScaleRun(c *validators.Context, def v1.ScaleDefinition) (*scaleRun, error) {
	runID := strings.TrimSpace(os.Getenv(runIDEnv))
	if runID == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"no run ID: "+runIDEnv+" names the load namespaces this check creates, and `aicr sweep` "+
				"reclaims them by reconstructing that name")
	}
	token, err := newOwnershipToken()
	if err != nil {
		return nil, err
	}
	return &scaleRun{
		ctx:       c,
		def:       def,
		runID:     runID,
		token:     token,
		namespace: v1.ScaleLoadNamespace(runID, def.Entry.Name, 0),
		result:    &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupUnreadable},
	}, nil
}

// execute runs the scenario and returns the record to emit alongside the
// outcome. The record is never nil: a failure before any load is still a
// record of a scenario that created nothing.
func (r *scaleRun) execute() (*ctrf.ScaleResult, error) {
	if reason, unmet, err := r.unmetPrerequisite(); err != nil {
		return r.result, err
	} else if unmet {
		r.result.Cleanup = ctrf.ScaleCleanupClean
		return r.result, validators.Skip("scale-prerequisite-unmet: " + reason)
	}

	plan, err := r.renderLoad()
	if err != nil {
		r.result.Cleanup = ctrf.ScaleCleanupClean
		return r.result, err
	}

	observers, err := r.startObservers()
	if err != nil {
		r.result.Cleanup = ctrf.ScaleCleanupClean
		return r.result, err
	}
	defer observers.stop()

	// From here the run has created, or tried to create, cluster objects.
	// Cleanup is best-effort and bounded by the termination grace period;
	// the orchestrator's inventory, not this deletion, is authoritative.
	defer r.cleanup()

	started := time.Now().UTC()
	var actionErr, windowErr error
	loadErr := r.applyLoad(plan)
	if loadErr != nil && !r.owns {
		// The load namespace was refused, so there is nothing of this run's
		// to disrupt or to count. Acting anyway would restart workloads for
		// a run that applied no load, and sampling would record somebody
		// else's pods as this run's owned load, in signed evidence.
		observers.stop()
		return r.result, loadErr
	}
	if loadErr == nil {
		// Only a run whose load actually went in may disrupt anything. The
		// measurement of a failed load is void either way, so restarting
		// real workloads for it would be disruption bought for nothing.
		issued := issueActions(r.ctx, r.def.Targets)
		// A no-op once finish() has run; it covers a future early return
		// between here and there, which would otherwise leak one watch and
		// one goroutine per target for the life of the pod -- and lose the
		// record of a disruption the run had already caused.
		defer func() { r.result.Actions = issued.abandon("the run ended before the observation window closed") }()
		// Read from the records as issued, not from the finished ones: an
		// action's issue time is set when the apiserver accepts the patch,
		// and what follows here must not run on a run that disrupted less
		// than the scenario declared.
		actionErr = unissuedActionsError(issued.records)
		windowErr = r.observeAfterActions(issued.records)
		if r.ctx.Ctx.Err() != nil {
			// The window did not run to term, so a replacement may have
			// arrived after the run stopped watching. Without this the
			// record would read as a complete observation of no
			// replacement -- an interrupted run reporting that the workload
			// did not roll, in signed evidence.
			issued.markIncomplete(
				"the observation window was cut short, so replacements may be missing")
		}
		// Read after the window, not before: the replacement observers run
		// for exactly the period the scenario declared for the effect to
		// arrive in, and the record is half-filled until they stop.
		r.result.Actions = issued.finish()
	}
	r.sampleLoad(started)
	observers.stop()
	r.collectMeasurements(plan, observers)

	r.result.Conditions = evaluateConditions(r.def.Entry.PassConditions, observers.readings())
	if loadErr != nil {
		return r.result, loadErr
	}
	// Ordered ahead of the window for the same reason the window is ordered
	// ahead of the conditions: an action that never went in is why there was
	// nothing to watch for.
	if actionErr != nil {
		return r.result, actionErr
	}
	// Ordered ahead of the conditions because a cut-short window is why the
	// conditions read the way they do: reporting them as the reason would
	// name a symptom of the run having stopped watching.
	if windowErr != nil {
		return r.result, windowErr
	}
	return r.result, unmetConditionsError(r.result.Conditions)
}
