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
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// scaleLoadSelector selects the namespaces a scale check's generated load
// lives in: the run, the validator's ownership labels, the scale-load
// component and the check's own hash. The hash is in the selector so one
// scenario's cleanup cannot reach another's load, which matters because
// scenarios of one run share a run ID and run one after another.
//
// It selects four of the six labels ScaleLoadNamespaceLabels stamps. The
// per-run token is not one of them: the orchestrator does not hold it at
// reclaim time, which is why `aicr sweep`, which reads it from the
// namespace, can require it and this cannot. Nothing here rests on the
// selector alone — every candidate must also match the name the run
// derives, and carry the check hash in both its label and that name — so
// the narrower predicate costs the selector nothing it was relied on for.
func scaleLoadSelector(runID, check string) string {
	return fmt.Sprintf("%s=%s,%s=%s,%s=%s,%s=%s",
		labels.RunID, runID,
		labels.ManagedBy, labels.ValueValidator,
		labels.Component, labels.ValueScaleLoad,
		labels.ScaleCheck, v1.ScaleCheckHash(check))
}

// reclaimScaleLoad deletes the load namespaces of the scale check and records
// the outcome on its result, as one of the ctrf.ScaleCleanup* states.
//
// The orchestrator's inventory is the authoritative one. The check deletes
// its own load too, but only as far as its termination grace allows, and a
// check that was killed deleted nothing — so what this reads is what the
// result reports, and a state is always recorded, including when the read
// itself failed.
//
// It never changes the scenario's verdict. What a run left behind is a fact
// about the cluster, not a judgement on the claim; the operator needs both,
// and conflating them would turn a slow namespace deletion into a failed
// scale claim.
func (v *Validator) reclaimScaleLoad(
	ctx context.Context,
	clientset kubernetes.Interface,
	builder *ctrf.Builder,
	check string,
) {

	if v.RunID == "" {
		// cleanupOwnedNamespaces returns an empty result for a run with no
		// ID rather than listing anything, and an empty result reads as
		// clean. Nothing was looked at, so nothing may be claimed: the one
		// state a cleanup must never report as nothing is not knowing.
		slog.Warn("no run ID, so what the scale load left behind cannot be established", "check", check)
		builder.SetScaleCleanup(check, string(PhaseScale), ctrf.ScaleCleanupUnreadable, nil)
		builder.AppendMessage(check, string(PhaseScale),
			"scale load cleanup: "+ctrf.ScaleCleanupUnreadable+
				": the run carries no ID, which is what a scale load namespace's name is derived from, "+
				"so no inventory of it could be taken")
		return
	}

	nsCtx, cancel := context.WithTimeout(ctx, defaults.ValidatorWorkloadNamespaceCleanupTimeout)
	defer cancel()

	checkHash := v1.ScaleCheckHash(check)
	res, err := v.cleanupOwnedNamespaces(nsCtx, clientset, namespaceOwnership{
		selector: scaleLoadSelector(v.RunID, check),
		owns: func(ns *corev1.Namespace) bool {
			// The hash is taken from the namespace's own label and must equal
			// the check's: the name alone reconstructs for any check whose
			// hash it embeds, and the label alone is something anyone can
			// stamp. Agreement between the two is the ownership claim.
			return ns.Labels[labels.ScaleCheck] == checkHash &&
				v1.IsScaleLoadNamespaceForCheckHash(ns.Name, v.RunID, checkHash)
		},
		what:   "scale load",
		reason: "the scale scenario's generated load is being reclaimed",
	})

	state, residue := scaleCleanupState(res, err)
	switch state {
	case ctrf.ScaleCleanupUnreadable:
		slog.Warn("could not establish what the scale load left behind",
			"check", check, "runID", v.RunID, "error", err)
	case ctrf.ScaleCleanupPending, ctrf.ScaleCleanupResidue:
		slog.Warn("scale load was not confirmed gone",
			"check", check, "runID", v.RunID, "cleanup", state, "namespaces", residue)
	}
	builder.SetScaleCleanup(check, string(PhaseScale), state, residue)
	if state != ctrf.ScaleCleanupClean {
		builder.AppendMessage(check, string(PhaseScale), scaleCleanupMessage(state, residue, err))
	}
}

// scaleCleanupState maps a namespace cleanup's outcome onto the four states
// ADR-033 defines, and the bounded list of what remains.
//
// A read that failed is unreadable rather than clean: not knowing is the one
// thing a cleanup state must never report as nothing. Namespaces still
// terminating are pending, because their deletion was accepted and the
// control plane will finish it; `aicr sweep` reports such a namespace as
// terminating rather than acting on it. A labeled namespace whose name this run does not
// derive is residue: the run did not delete it and will not, so it is left
// for a person to look at.
func scaleCleanupState(res runNamespaceCleanup, err error) (string, []string) {
	switch {
	case err != nil:
		return ctrf.ScaleCleanupUnreadable, boundResidue(append(slices.Clone(res.Terminating), res.Skipped...))
	case len(res.Skipped) > 0:
		return ctrf.ScaleCleanupResidue, boundResidue(append(slices.Clone(res.Skipped), res.Terminating...))
	case len(res.Terminating) > 0:
		return ctrf.ScaleCleanupPending, boundResidue(res.Terminating)
	default:
		return ctrf.ScaleCleanupClean, nil
	}
}

// boundResidue sorts and truncates the residue list. It flows into a
// ConfigMap and a rendered report, and the number of namespaces is the
// scenario's to choose.
func boundResidue(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := slices.Clone(names)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > defaults.ScaleMaxResidueEntries {
		// The last entry says how many names it stands for, rather than the
		// list simply stopping. An operator who reads a bounded list with no
		// mark of where it was cut reasonably takes it for everything that
		// was left behind, and would clean up less than the run left.
		dropped := len(out) - (defaults.ScaleMaxResidueEntries - 1)
		out = append(out[:defaults.ScaleMaxResidueEntries-1],
			"(and "+strconv.Itoa(dropped)+" more)")
	}
	return out
}

// scaleCleanupMessage is what the operator reads beside the verdict when the
// load was not confirmed gone.
func scaleCleanupMessage(state string, residue []string, err error) string {
	msg := "scale load cleanup: " + state
	if len(residue) > 0 {
		msg += " (" + strings.Join(residue, ", ") + ")"
	}
	if err != nil {
		msg += ": " + err.Error()
	}
	return msg
}
