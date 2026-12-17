// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package aicr

import (
	"encoding/json"
	"log/slog"
	"time"

	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
)

// toInternalAgentConfig copies every public field of the facade AgentConfig
// onto a fresh snapshotter.AgentConfig.
//
// The two structs are a field-for-field mirror, enforced by
// TestAgentConfigMirrorsInternal rather than by convention: adding a field to
// either side without plumbing it here fails that test instead of silently
// leaving the new field at its zero value on every snapshot run.
//
// Deliberately unexported. CollectSnapshot is the only projection point, and
// every in-tree snapshot Job goes through it; an exported spelling with no
// caller outside this package is the drift #2021 exists to remove, not add.
// The CLI's local (in-pod) collection path does not need it — it deploys no
// Job and builds a collector.Factory and serializer.Serializer from its own
// options instead.
func toInternalAgentConfig(cfg *AgentConfig) *snapshotter.AgentConfig {
	if cfg == nil {
		return nil
	}
	return &snapshotter.AgentConfig{
		Kubeconfig:         cfg.Kubeconfig,
		Namespace:          cfg.Namespace,
		Image:              cfg.Image,
		ImagePullSecrets:   cfg.ImagePullSecrets,
		JobName:            cfg.JobName,
		ServiceAccountName: cfg.ServiceAccountName,
		NodeSelector:       cfg.NodeSelector,
		Tolerations:        cfg.Tolerations,
		Timeout:            cfg.Timeout,
		Cleanup:            cfg.Cleanup,
		Output:             cfg.Output,
		Debug:              cfg.Debug,
		Privileged:         cfg.Privileged,
		RequireGPU:         cfg.RequireGPU,
		RuntimeClassName:   cfg.RuntimeClassName,
		TemplatePath:       cfg.TemplatePath,
		MaxNodesPerEntry:   cfg.MaxNodesPerEntry,
		OS:                 cfg.OS,
		ClusterConfigPath:  cfg.ClusterConfigPath,
		DiscoverNetwork:    cfg.DiscoverNetwork,
		BootstrapNICDaemon: cfg.BootstrapNICDaemon,
		Requests:           cfg.Requests,
		Limits:             cfg.Limits,
		AKSGPUPoolsPath:    cfg.AKSGPUPoolsPath,
		RunID:              cfg.RunID,
		NameBase:           cfg.NameBase,
		OKEAddonsPath:      cfg.OKEAddonsPath,
		GKEGPUPoolsPath:    cfg.GKEGPUPoolsPath,
	}
}

// WrapSnapshot wraps a pkg/snapshotter.Snapshot in the facade Snapshot
// type so callers that load snapshots externally (e.g., the CLI reading
// a YAML file) can pass them to facade methods. Returns nil for nil input.
func WrapSnapshot(s *snapshotter.Snapshot) *Snapshot {
	return fromInternalSnapshot(s)
}

// WrapResolved wraps an already-resolved pkg/recipe.RecipeResult — typically
// one obtained from RecipeResult.Resolved() and then projected by the caller —
// back into the facade shape so it can be handed to SelectFromRecipeWithContext.
// Returns nil for nil input.
//
// The wrapped result is QUERYABLE ONLY. It carries no owning Client, so
// Client.MakeBundle, Client.BundleComponents, and Client.ValidateState reject
// it with ErrCodeInvalidRequest; use Client.AdoptRecipe for those. The
// caller-supplied result keeps whatever DataProvider it was already bound to,
// so hydration resolves against the same source that produced it — no deep
// copy, no re-validation, no provider rebinding.
//
// The REST query handler is the motivating in-tree caller: it projects a
// legacy (/v1) view of a resolved recipe before selecting, and WrapResolved
// lets it run the facade's selector rather than an inlined hydrate+select
// pair that can drift.
func WrapResolved(r *recipe.RecipeResult) *RecipeResult {
	if r == nil {
		return nil
	}
	var name string
	if r.Criteria != nil {
		name = r.Criteria.String()
	}
	return facadeResultFromInternal(r, name)
}

// fromInternalSnapshot wraps a pkg/snapshotter.Snapshot in the facade
// Snapshot type, hoisting identifying metadata to public fields and
// stashing the original pointer in the unexported internal field for
// round-trip through ValidateState. CapturedAt is parsed best-effort
// from metadata.timestamp (RFC 3339); an unparseable value leaves
// CapturedAt zero.
func fromInternalSnapshot(snap *snapshotter.Snapshot) *Snapshot {
	if snap == nil {
		return nil
	}
	out := &Snapshot{
		APIVersion: snap.APIVersion,
		Kind:       string(snap.Kind),
		internal:   snap,
	}
	if ts, ok := snap.Metadata["timestamp"]; ok {
		if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			out.CapturedAt = parsed
		}
	}
	return out
}

// toInternalSnapshot returns the pkg/snapshotter.Snapshot a facade
// Snapshot wraps. When internal is set (the common CollectSnapshot →
// ValidateState path), the original pointer is reused so no measurement
// data is reserialized. When internal is nil (test placeholders), a
// minimal snapshotter.Snapshot is reconstructed from public fields so
// downstream nil-check paths see a non-nil value.
func toInternalSnapshot(s *Snapshot) *snapshotter.Snapshot {
	if s == nil {
		return nil
	}
	if s.internal != nil {
		return s.internal
	}
	out := &snapshotter.Snapshot{}
	out.APIVersion = s.APIVersion
	out.Kind = header.Kind(s.Kind)
	return out
}

// fromInternalPhaseResults translates the validator's slice to the
// facade slice. nil/empty input returns nil so callers can use
// len() == 0 checks.
func fromInternalPhaseResults(in []*validator.PhaseResult) []*PhaseResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]*PhaseResult, len(in))
	for i, p := range in {
		out[i] = fromInternalPhaseResult(p)
	}
	return out
}

// fromInternalPhaseResult wraps a single validator.PhaseResult. The CTRF
// report is exposed three ways: as a typed *ctrf.Report (Report,
// preserved for in-tree consumers that merge reports via
// ctrf.MergeReports), as ReportSummary counts (Summary), and as marshaled
// CTRF JSON (RawReport, for callers that don't want a Go-type
// dependency).
func fromInternalPhaseResult(p *validator.PhaseResult) *PhaseResult {
	if p == nil {
		return nil
	}
	out := &PhaseResult{
		Phase:    fromInternalPhase(p.Phase),
		Status:   p.Status,
		Duration: p.Duration,
		Report:   p.Report,
	}
	if p.Report != nil {
		s := p.Report.Results.Summary
		out.Summary = ReportSummary{
			Tests:   s.Tests,
			Passed:  s.Passed,
			Failed:  s.Failed,
			Skipped: s.Skipped,
			Pending: s.Pending,
			Other:   s.Other,
		}
		if raw, err := json.Marshal(p.Report); err == nil {
			out.RawReport = raw
		} else {
			slog.Warn("failed to marshal CTRF report for facade RawReport — Summary remains accurate",
				"phase", p.Phase, "error", err)
		}
	}
	return out
}

// toInternalPhaseResults translates facade PhaseResults back into the
// validator slice for evidence emission. The typed *ctrf.Report is carried
// through so attestation.Emit receives the full per-phase report. nil/empty
// input returns nil; nil elements are skipped (the attestation builder
// iterates rather than indexes, so dropping nils is loss-free).
func toInternalPhaseResults(in []*PhaseResult) []*validator.PhaseResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]*validator.PhaseResult, 0, len(in))
	for _, p := range in {
		if p == nil {
			continue
		}
		out = append(out, &validator.PhaseResult{
			Phase:    validator.Phase(p.Phase),
			Status:   p.Status,
			Report:   p.Report,
			Duration: p.Duration,
		})
	}
	return out
}

// fromInternalPhase is the typed lift from validator.Phase to facade Phase.
func fromInternalPhase(p validator.Phase) Phase { return Phase(p) }

// WrapCriteria projects a pkg/recipe.Criteria into the facade Criteria
// shape. Use this at the boundary where in-tree callers (CLI/API
// handlers) hand a parsed criteria — produced by recipe.ParseCriteriaFromRequest
// or recipe.BuildCriteriaWithRegistry — to facade methods such as
// Client.ResolveRecipeFromCriteria. Returns nil for nil input.
//
// Round-trip: WrapCriteria(c) then toInternalCriteria projects back to the
// pkg/recipe.Criteria enum-typed shape; the round-trip is lossless because
// the facade carries plain strings for the same set of named enum fields
// (Service/Accelerator/Intent/OS/Platform) plus Nodes.
func WrapCriteria(c *recipe.Criteria) *Criteria {
	if c == nil {
		return nil
	}
	return &Criteria{
		Service:     string(c.Service),
		Accelerator: string(c.Accelerator),
		Intent:      string(c.Intent),
		OS:          string(c.OS),
		Platform:    string(c.Platform),
		Nodes:       c.Nodes,
	}
}

// ToInternalCriteria projects a facade Criteria back onto the upstream
// pkg/recipe shape, parsing the plain-string fields into their enum types.
// Returns nil for nil input.
//
// The counterpart to WrapCriteria, and the same bridge role ToInternalAllowLists
// plays: a caller that derived criteria from an AICRConfig via
// Config.RecipeCriteria but must hand them to a pkg/recipe API needs a
// supported way across, rather than reconstructing the enums by hand.
func ToInternalCriteria(c *Criteria) *recipe.Criteria {
	return toInternalCriteria(c)
}

// toInternalCriteria translates a facade Criteria back into the
// pkg/recipe.Criteria enum-typed shape the resolver consumes. The string
// values are wrapped in the corresponding pkg/recipe enum types without
// validation — registry-strict mode at resolve time is the gate that
// rejects unknown values (with ErrCodeInvalidRequest). A deprecated value is
// rewritten to its replacement, since no catalog entry matches it.
func toInternalCriteria(c *Criteria) *recipe.Criteria {
	if c == nil {
		return nil
	}
	internal := &recipe.Criteria{
		Service:     recipe.CriteriaServiceType(c.Service),
		Accelerator: recipe.CriteriaAcceleratorType(c.Accelerator),
		Intent:      recipe.CriteriaIntentType(c.Intent),
		OS:          recipe.CriteriaOSType(c.OS),
		Platform:    recipe.CriteriaPlatformType(c.Platform),
		Nodes:       c.Nodes,
	}
	if notice, deprecated := internal.NormalizeDeprecated(); deprecated {
		warnDeprecation(notice)
	}
	return internal
}

// WrapAllowLists projects a pkg/recipe.AllowLists into the facade
// AllowLists shape. Use at the boundary where in-tree callers parse
// allowlists from configuration (e.g., recipe.ParseAllowListsFromEnv)
// and hand them to the facade. Returns nil for nil input.
//
// The facade slices are independent copies; mutating either side after
// wrap does not affect the other.
func WrapAllowLists(al *recipe.AllowLists) *AllowLists {
	if al == nil {
		return nil
	}
	return &AllowLists{
		Accelerators: stringsFromTypes(al.Accelerators),
		Services:     stringsFromTypes(al.Services),
		Intents:      stringsFromTypes(al.Intents),
		OSTypes:      stringsFromTypes(al.OSTypes),
	}
}

// ToInternalAllowLists translates a facade AllowLists into the
// pkg/recipe.AllowLists enum-typed shape the resolver consumes. The
// string values are wrapped in the corresponding pkg/recipe enum types
// without validation; registry-strict mode at resolve time rejects
// unknown values.
//
// Exposed so in-tree adapters (e.g., the REST handler's pre-check)
// share the same facade→internal projection as the Client's internal
// backstop, instead of inlining a parallel mapping that can drift if
// AllowLists gains a field.
func ToInternalAllowLists(al *AllowLists) *recipe.AllowLists {
	if al == nil {
		return nil
	}
	// Requests are compared after their own deprecated values are rewritten,
	// so an allowlist entry spelled the earlier way has to be rewritten too.
	accelerators := typesFromStrings[recipe.CriteriaAcceleratorType](al.Accelerators)
	for i, accelerator := range accelerators {
		entry := recipe.Criteria{Accelerator: accelerator}
		if notice, deprecated := entry.NormalizeDeprecated(); deprecated {
			notice.Subject += " in an allowlist"
			warnDeprecation(notice)
		}
		accelerators[i] = entry.Accelerator
	}
	return &recipe.AllowLists{
		Accelerators: accelerators,
		Services:     typesFromStrings[recipe.CriteriaServiceType](al.Services),
		Intents:      typesFromStrings[recipe.CriteriaIntentType](al.Intents),
		OSTypes:      typesFromStrings[recipe.CriteriaOSType](al.OSTypes),
	}
}

// stringsFromTypes converts a slice of pkg/recipe enum-typed strings to
// a plain []string. Returns nil for nil/empty input so the facade can
// retain the upstream IsEmpty semantics (nil = "accept all").
func stringsFromTypes[T ~string](in []T) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = string(v)
	}
	return out
}

// typesFromStrings converts a plain []string to a slice of pkg/recipe
// enum-typed strings. Returns nil for nil/empty input.
func typesFromStrings[T ~string](in []string) []T {
	if len(in) == 0 {
		return nil
	}
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = T(v)
	}
	return out
}
