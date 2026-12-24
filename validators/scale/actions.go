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

package main

import (
	"context"
	stderrors "errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// restartedAtAnnotation is the annotation a rollout restart stamps on a
// workload's pod template. Patching it is what `kubectl rollout restart`
// does, and it is the whole of the restart operation: the controller rolls
// the pods, and the scenario's observers record what that did.
const restartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"

// issuedActions is one scenario's disruptive actions: the record of each,
// and the observer still watching for the replacement each one caused.
//
// The two are separate because they finish at different times. Issuing ends
// when the apiserver accepts the patch; the replacement arrives over the
// scenario's observation window, so the records are completed by finish()
// once that window has closed.
type issuedActions struct {
	// records is one entry per declared action, in declaration order.
	records []ctrf.ScaleActionResult
	// watchers holds a running observer per action that has one, each
	// naming the record index it completes. An action that failed to issue,
	// or whose target's pods could not be watched, has none.
	watchers []*replacementWatch
}

// replacementWatch is one running replacement observer and the record it
// belongs to.
type replacementWatch struct {
	index int
	obs   *replacementObserver
	stop  func()
}

// markIncomplete tells every running replacement observer that the window it
// is watching did not run to term.
//
// It cannot live in the watch loop. A clean stop() cancels the same context
// an interruption does, so from inside the loop the two are indistinguishable
// -- only the caller that owns the window knows which one happened.
func (a *issuedActions) markIncomplete(detail string) {
	if a == nil {
		return
	}
	for _, w := range a.watchers {
		w.obs.markIncomplete(detail)
	}
}

// abandon ends the observation early and returns the records anyway, for a
// path that leaves execute() between issuing and finishing.
//
// Stopping the watches there is only half of it: such a path has already
// disrupted the cluster, and dropping the records would leave the run's
// signed evidence with no account of what it did -- worse than the absent
// Replacement the design reserves for an action nobody watched. Claiming
// the window closed would be worse still, so every record the stop reaches
// is marked incomplete first.
//
// It is a no-op on the ordinary path, where finish() has emptied the list.
func (a *issuedActions) abandon(detail string) []ctrf.ScaleActionResult {
	if a == nil {
		return nil
	}
	a.markIncomplete(detail)
	return a.finish()
}

// finish stops every replacement observer and records what it observed. It
// is safe to call more than once; the second call has nothing left to stop.
func (a *issuedActions) finish() []ctrf.ScaleActionResult {
	if a == nil {
		return nil
	}
	for _, w := range a.watchers {
		w.stop()
		a.records[w.index].Replacement = w.obs.result()
	}
	a.watchers = nil
	return a.records
}

// issueActions performs every declared disruptive action, in declaration
// order, and records each as issued.
//
// It performs only what the orchestrator resolved. The targets come from the
// definition the run's digest binds, already resolved to a namespace against
// the recipe, so the pod cannot widen the set: a scenario touches what it
// declared and nothing else (ADR-033).
//
// An action that fails to issue is recorded without an issue time and logged.
// The run continues, because the remaining actions and the observations are
// still what the scenario asked for, and a half-performed disruption that is
// reported as such is more useful than one that aborts the measurement.
//
// Whether such an action keeps its replacement observer turns on whether the
// apiserver rejected the patch. A rejected one disrupted nothing, so anything
// the observer went on to see would belong to something else. Every other
// failure -- a deadline, a dropped connection, a 5xx -- leaves this process
// unable to say whether the patch landed, and there the observation is the
// only thing that can: it is kept, and marked incomplete so the record says
// the patch may have been applied.
//
// The caller must call finish() on the result once the observation window has
// closed, which is what fills in each action's observed replacement.
func issueActions(c *validators.Context, targets []v1.ResolvedScaleTarget) *issuedActions {
	out := &issuedActions{}
	if len(targets) == 0 {
		return out
	}
	allowed := declaredNamespaces(c)
	out.records = make([]ctrf.ScaleActionResult, 0, len(targets))
	for _, target := range targets {
		record := ctrf.ScaleActionResult{
			Operation: string(target.Operation),
			Target:    target.Namespace + "/" + string(target.Kind) + "/" + target.Name,
		}
		// Matched against the target's OWN component, not against the union
		// of declared namespaces. The orchestrator resolves the two
		// consistently, so a target naming component A in component B's
		// namespace is a definition that changed between resolution and
		// here — which is the case this gate exists for.
		if ns, declared := allowed[target.ComponentRef]; !declared || ns != target.Namespace {
			// Checked here even though the orchestrator resolved it. This is
			// the only path that mutates an object the run did not create,
			// and it reaches pre-existing workloads with the pod's own
			// service account. The create path is gated to an owned
			// namespace and to namespaced kinds; leaving the disruptive path
			// ungated would put the weaker check on the stronger capability,
			// and the scenario is partly user-authored.
			slog.Error("refusing a disruptive action: the target's namespace is not where the recipe puts its component",
				"operation", target.Operation, "target", record.Target, "componentRef", target.ComponentRef)
			out.records = append(out.records, record)
			continue
		}
		// Started before the patch, never after: a replacement that arrives
		// while the observer is still being set up is a replacement the
		// record would otherwise miss and report as none.
		watcher := watchReplacement(c, target)
		issuedAt, err := issueAction(c, target)
		if err != nil {
			slog.Error("failed to issue a disruptive action",
				"operation", target.Operation, "target", record.Target, "error", err)
			switch {
			case watcher == nil:
			case patchWasRejected(err):
				// Nothing was disrupted, so nothing the observer goes on to
				// see belongs to this action.
				watcher.stop()
				watcher = nil
			default:
				// The patch may already have been applied: a deadline or a
				// dropped connection says only that this process never read
				// the answer. Dropping the observer here is the one moment
				// it would have been decisive, and the record would then
				// read as a cluster this run did not touch.
				watcher.obs.markIncomplete(
					"the restart patch failed without the apiserver rejecting it, so it may have been applied")
			}
		} else {
			record.IssuedAt = issuedAt.UTC().Format(time.RFC3339)
		}
		if watcher != nil {
			watcher.index = len(out.records)
			out.watchers = append(out.watchers, watcher)
		}
		out.records = append(out.records, record)
	}
	return out
}

// patchWasRejected reports whether err proves the patch never took effect.
//
// An allowlist, not a denylist: only an answer from the apiserver refusing
// the request, or a refusal this runner made before sending one, says the
// workload was not disrupted. Everything else -- a deadline, a reset
// connection, a 5xx, an error shape added to client-go later -- means this
// process did not read the answer, which is not the same as there being
// none. Guessing wrong in that direction discards the observation of a
// disruption the run really caused, in signed evidence.
//
// A 408 is excluded for the same reason: the apiserver timed the request
// out, not the change.
func patchWasRejected(err error) bool {
	if stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
		// This runner refused the operation or the kind, so nothing was
		// ever sent.
		return true
	}
	var status apierrors.APIStatus
	if !stderrors.As(err, &status) {
		return false
	}
	code := int(status.Status().Code)
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError &&
		code != http.StatusRequestTimeout
}

// declaredNamespaces returns the namespaces of the recipe's enabled
// componentRefs: the set a scenario's targets were resolved against, and so
// the only namespaces a disruptive action may reach.
//
// An empty set disables every action, which is the fail-closed direction: a
// run that cannot tell what the recipe deploys cannot tell what it may
// disrupt either.
func declaredNamespaces(c *validators.Context) map[string]string {
	out := make(map[string]string)
	for _, ref := range c.ValidationInput.GetComponentRefs() {
		if !ref.IsEnabled() {
			continue
		}
		if ns := strings.TrimSpace(ref.Namespace); ns != "" {
			out[ref.Name] = ns
		}
	}
	return out
}

// issueAction performs one action and returns when it was issued.
//
// Errors:
//   - ErrCodeInvalidRequest for an operation this build cannot perform. The
//     catalog rejects one already, so reaching this means an entry bypassed
//     ScaleEntry.Validate.
//   - ErrCodeInternal when the patch fails.
func issueAction(c *validators.Context, target v1.ResolvedScaleTarget) (time.Time, error) {
	if target.Operation != v1.ScaleOperationRestart {
		return time.Time{}, errors.New(errors.ErrCodeInvalidRequest,
			"this runner cannot perform operation "+string(target.Operation))
	}
	ctx, cancel := c.Timeout(defaults.ScaleActionTimeout)
	defer cancel()
	issuedAt := time.Now()
	patch := restartPatch(issuedAt)
	if err := patchWorkload(ctx, c.Clientset, target, patch); err != nil {
		return time.Time{}, err
	}
	return issuedAt, nil
}

// restartPatch is the strategic-merge patch that rolls a workload's pods.
func restartPatch(at time.Time) []byte {
	return []byte(`{"spec":{"template":{"metadata":{"annotations":{"` +
		restartedAtAnnotation + `":"` + at.UTC().Format(time.RFC3339) + `"}}}}}`)
}

// patchWorkload applies patch to the one workload target names.
//
// Errors:
//   - ErrCodeInternal when the patch fails.
func patchWorkload(ctx context.Context, client kubernetes.Interface, target v1.ResolvedScaleTarget, patch []byte) error {
	apps := client.AppsV1()
	opts := metav1.PatchOptions{}
	var err error
	switch target.Kind {
	case v1.ScaleTargetDeployment:
		_, err = apps.Deployments(target.Namespace).Patch(ctx, target.Name, types.StrategicMergePatchType, patch, opts)
	case v1.ScaleTargetStatefulSet:
		_, err = apps.StatefulSets(target.Namespace).Patch(ctx, target.Name, types.StrategicMergePatchType, patch, opts)
	case v1.ScaleTargetDaemonSet:
		_, err = apps.DaemonSets(target.Namespace).Patch(ctx, target.Name, types.StrategicMergePatchType, patch, opts)
	default:
		return errors.New(errors.ErrCodeInvalidRequest, "this runner cannot target kind "+string(target.Kind))
	}
	if err != nil {
		return clusterErr(ctx,
			"failed to restart "+target.Namespace+"/"+string(target.Kind)+"/"+target.Name, err)
	}
	return nil
}
