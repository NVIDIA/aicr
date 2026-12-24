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
	"log/slog"
	"strings"
	"time"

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
func issueActions(c *validators.Context, targets []v1.ResolvedScaleTarget) []ctrf.ScaleActionResult {
	if len(targets) == 0 {
		return nil
	}
	allowed := declaredNamespaces(c)
	out := make([]ctrf.ScaleActionResult, 0, len(targets))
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
			out = append(out, record)
			continue
		}
		issuedAt, err := issueAction(c, target)
		if err != nil {
			slog.Error("failed to issue a disruptive action",
				"operation", target.Operation, "target", record.Target, "error", err)
		} else {
			record.IssuedAt = issuedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, record)
	}
	return out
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
