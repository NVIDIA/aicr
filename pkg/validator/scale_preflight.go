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
	"strings"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// ScaleRunnerAbsent is the verdict of a live scale run in this release: the
// contract is resolved and validated, but no runner executes scenarios.
// Failing closed keeps a requested scale phase from reporting a result it did
// not produce. The CLI returns the same error before it captures a snapshot.
// It is ErrCodeInvalidRequest, not ErrCodeUnavailable: the verdict does not
// depend on the cluster, so a caller that retries ErrCodeUnavailable while a
// cluster comes up must not retry it. Remove it together with the runner's
// introduction.
func ScaleRunnerAbsent() error {
	return errors.New(errors.ErrCodeInvalidRequest,
		"the scale phase runner is not available in this build: scale checks were resolved and validated but not executed")
}

// PreflightScale resolves the scale contract against the validator catalog
// without touching a cluster: the recipe must opt in, every check must name a
// scale catalog entry, and each selected entry must be well formed, reference
// enabled recipe components, and fit the operation budget. It is the guard
// ValidatePhases and ValidatePhase run first for the scale phase, exposed so
// a caller that does cluster work of its own can reject before it starts.
func (v *Validator) PreflightScale(ctx context.Context, validationInput *v1.ValidationInput) error {
	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}
	return v.preflightScale(cat, validationInput)
}

// validateScale runs the scale phase for ValidatePhases and ValidatePhase. It
// ends before anything cluster-side: no readiness evaluation (scale skips the
// ordinary readiness constraints), no catalog-derived inputs, no namespace,
// RBAC, ConfigMap or Job.
func (v *Validator) validateScale(ctx context.Context, validationInput *v1.ValidationInput) ([]*PhaseResult, error) {
	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}
	if err = v.preflightScale(cat, validationInput); err != nil {
		return nil, err
	}
	if !v.NoCluster {
		return nil, ScaleRunnerAbsent()
	}
	builder := ctrf.NewBuilder("aicr", v.Version, string(PhaseScale))
	for _, entry := range cat.ScaleChecks(validationInput) {
		slog.Info("scale scenario selected", "check", entry.Name, "disruptiveActions", entry.DisruptiveActions)
		builder.AddSkippedWithExtra(entry.Name, string(PhaseScale), "skipped - no-cluster mode",
			map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonNoCluster})
	}
	return []*PhaseResult{{Phase: PhaseScale, Status: ctrf.StatusSkipped, Report: builder.Build()}}, nil
}

// scaleSkipChecksUnsupported is the verdict on a skip list for the scale
// phase, shared by PreflightSkipChecks and the scale preflight so both reject
// the same selection the same way.
func scaleSkipChecksUnsupported() error {
	return errors.New(errors.ErrCodeInvalidRequest,
		"skipChecks is not supported with the scale phase; remove the scenario from validation.scale.checks instead")
}

// preflightScale aggregates every contract defect into one ErrCodeInvalidRequest.
func (v *Validator) preflightScale(cat *catalog.ValidatorCatalog, validationInput *v1.ValidationInput) error {
	if len(v.SkipChecks) > 0 {
		return scaleSkipChecksUnsupported()
	}
	if len(declaredScaleChecks(validationInput)) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"recipe declares no validation.scale.checks; scale checks are an explicit opt-in")
	}

	var problems []string
	for _, u := range cat.UnmatchedScaleChecks(validationInput) {
		if u.OtherPhase != "" {
			problems = append(problems, fmt.Sprintf(
				"declared scale check %q matches no scale entry in the catalog (found under phase: %s)", u.Name, u.OtherPhase))
			continue
		}
		problems = append(problems, fmt.Sprintf("declared scale check %q matches no scale entry in the catalog", u.Name))
	}
	for _, name := range v1.DuplicateChecks(PhaseScale, validationInput) {
		problems = append(problems, fmt.Sprintf("declared scale check %q is declared more than once", name))
	}

	refs := make(map[string]recipe.ComponentRef)
	for _, ref := range validationInput.GetComponentRefs() {
		refs[ref.Name] = ref
	}
	for _, entry := range cat.ScaleChecks(validationInput) {
		if err := entry.Validate(); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if envelope := v1.ScaleCheckEnvelope(entry.Timeout); envelope >= defaults.ValidationOperationTimeout ||
			envelope >= defaults.ValidationSweepMinAge {

			problems = append(problems, fmt.Sprintf(
				"scale check %q: per-check envelope %s (timeout %s) must stay strictly below the operation budget %s and the sweep age floor %s",
				entry.Name, envelope, entry.Timeout, defaults.ValidationOperationTimeout, defaults.ValidationSweepMinAge))
		}
		for _, name := range entry.Workload.Components {
			ref, found := refs[name]
			switch {
			case !found:
				problems = append(problems, fmt.Sprintf(
					"scale check %q references component %q which is not in the recipe's componentRefs", entry.Name, name))
			case !ref.IsEnabled():
				problems = append(problems, fmt.Sprintf(
					"scale check %q references component %q which is disabled (overrides.enabled or overrides.install is false)", entry.Name, name))
			}
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		"scale validation does not match the validator catalog:\n  - "+strings.Join(problems, "\n  - "))
}

func declaredScaleChecks(validationInput *v1.ValidationInput) []string {
	if validationInput == nil || validationInput.Config.Scale == nil {
		return nil
	}
	return validationInput.Config.Scale.Checks
}
