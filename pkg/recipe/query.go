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

package recipe

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
)

const (
	hydratedNameKey = "name"
	hydratedModeKey = "mode"
)

// HydrateResult builds a fully hydrated map from a RecipeResult.
// Component values are merged via GetValuesForComponent so the output
// contains the final resolved configuration, not file references.
//
// Internally derives a defaults.FileReadTimeout-bounded context so a hung
// backing store still returns instead of blocking the goroutine. Callers
// that hold a context.Context should use HydrateResultWithContext so the
// caller's deadline propagates to the underlying values reads.
func HydrateResult(result *RecipeResult) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.FileReadTimeout)
	defer cancel()
	return HydrateResultWithContext(ctx, result)
}

// projectObservedStates copies the snapshot-observed metadata states into
// metadata. They are omitempty in the recipe schema, so each is projected
// only when recorded to keep `aicr query` output matching the recipe YAML
// and the OpenAPI schema.
func projectObservedStates(metadata map[string]any, m *RecipeResultMetadata) {
	for key, value := range map[string]string{
		"gpuDriverState":           m.GPUDriverState,
		"mariaDBOperatorState":     m.MariaDBOperatorState,
		"defaultStorageClassState": m.DefaultStorageClassState,
		"perconaOperatorState":     m.PerconaOperatorState,
		"rdmaNamespaceMode":        m.RDMANamespaceMode,
	} {
		if value != "" {
			metadata[key] = value
		}
	}
}

// constraintEntries projects constraints for query output.
func constraintEntries(constraints []Constraint) []map[string]any {
	list := make([]map[string]any, 0, len(constraints))
	for _, c := range constraints {
		entry := map[string]any{
			hydratedNameKey: c.Name,
			keyValue:        c.Value,
		}
		if c.Severity != "" {
			entry["severity"] = c.Severity
		}
		if c.Remediation != "" {
			entry["remediation"] = c.Remediation
		}
		if c.Unit != "" {
			entry["unit"] = c.Unit
		}
		list = append(list, entry)
	}
	return list
}

// hydrateValidationPhase projects one validation phase; empty fields are omitted.
func hydrateValidationPhase(p *ValidationPhase) map[string]any {
	phase := map[string]any{}
	if p.Timeout != "" {
		phase["timeout"] = p.Timeout
	}
	if len(p.Constraints) > 0 {
		phase["constraints"] = constraintEntries(p.Constraints)
	}
	if len(p.Checks) > 0 {
		phase["checks"] = stringsToAny(p.Checks)
	}
	if ns := p.NodeSelection; ns != nil {
		nodeSelection := map[string]any{}
		if len(ns.Selector) > 0 {
			// Select descends only into map[string]any.
			selector := make(map[string]any, len(ns.Selector))
			for k, v := range ns.Selector {
				selector[k] = v
			}
			nodeSelection["selector"] = selector
		}
		if ns.MaxNodes > 0 {
			nodeSelection["maxNodes"] = ns.MaxNodes
		}
		if len(ns.ExcludeNodes) > 0 {
			nodeSelection["excludeNodes"] = stringsToAny(ns.ExcludeNodes)
		}
		if len(nodeSelection) > 0 {
			phase["nodeSelection"] = nodeSelection
		}
	}
	if p.Infrastructure != "" {
		phase["infrastructure"] = p.Infrastructure
	}
	return phase
}

// hydrateValidation projects the effective validation phases so
// `aicr query --selector validation.<phase>` resolves. A phase with nothing to
// project is omitted, so scale appears only when the recipe opts in.
func hydrateValidation(v *ValidationConfig) map[string]any {
	if v == nil {
		return nil
	}
	out := map[string]any{}
	for name, p := range map[string]*ValidationPhase{
		"readiness":   v.Readiness,
		"deployment":  v.Deployment,
		"performance": v.Performance,
		"conformance": v.Conformance,
	} {
		if p == nil {
			continue
		}
		if phase := hydrateValidationPhase(p); len(phase) > 0 {
			out[name] = phase
		}
	}
	if v.Scale != nil && len(v.Scale.Checks) > 0 {
		out["scale"] = map[string]any{"checks": stringsToAny(v.Scale.Checks)}
	}
	return out
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// HydrateResultWithContext builds a fully hydrated map from a RecipeResult,
// honoring ctx for cancellation/timeout on the underlying values reads.
func HydrateResultWithContext(ctx context.Context, result *RecipeResult) (map[string]any, error) {
	if result == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe result is nil")
	}
	// A recipe saved by an earlier release answers a query as a recipe
	// resolved now would.
	result = result.InCurrentSpellings()

	metadata := map[string]any{
		"version":            result.Metadata.Version,
		"appliedOverlays":    result.Metadata.AppliedOverlays,
		"excludedOverlays":   result.Metadata.ExcludedOverlays,
		"constraintWarnings": result.Metadata.ConstraintWarnings,
	}
	projectObservedStates(metadata, &result.Metadata)
	if result.Metadata.Catalog != nil {
		metadata["catalog"] = map[string]any{
			hydratedModeKey: result.Metadata.Catalog.Mode,
			"digest":        result.Metadata.Catalog.Digest,
		}
	}
	if result.Metadata.SelectedProfile != nil {
		metadata["selectedProfile"] = map[string]any{
			hydratedNameKey: result.Metadata.SelectedProfile.Name,
			"value":         result.Metadata.SelectedProfile.Value,
			"ownedPaths":    cloneOwnedPaths(result.Metadata.SelectedProfile.OwnedPaths),
		}
		if result.Metadata.SelectedProfile.Advertiser != "" {
			metadata["selectedProfile"].(map[string]any)["advertiser"] =
				result.Metadata.SelectedProfile.Advertiser
		}
	}

	hydrated := map[string]any{
		"kind":            result.Kind,
		"apiVersion":      result.APIVersion,
		"metadata":        metadata,
		"deploymentOrder": result.DeploymentOrder,
	}

	if result.Criteria != nil {
		hydrated["criteria"] = map[string]any{
			"service":     string(result.Criteria.Service),
			"accelerator": string(result.Criteria.Accelerator),
			"intent":      string(result.Criteria.Intent),
			"os":          string(result.Criteria.OS),
			"platform":    string(result.Criteria.Platform),
			"nodes":       result.Criteria.Nodes,
		}
	}
	if result.Configuration != nil {
		configuration := make(map[string]any)
		if result.Configuration.Slurm != nil {
			slurm := make(map[string]any)
			if result.Configuration.Slurm.Accounting != nil {
				slurm["accounting"] = map[string]any{
					hydratedModeKey: string(result.Configuration.Slurm.Accounting.Mode),
				}
			}
			configuration["slurm"] = slurm
		}
		// Every section of RecipeConfiguration must be projected here or the
		// decision is invisible to `aicr query --selector` and absent from
		// hydrated output, even though the recipe records it.
		if result.Configuration.RuntimeInventory != nil {
			configuration["runtimeInventory"] = map[string]any{
				hydratedModeKey: string(result.Configuration.RuntimeInventory.Mode),
			}
		}
		if result.Configuration.GKE != nil {
			mapping := make([]any, 0, len(result.Configuration.GKE.TCPXOInterfaces))
			for _, entry := range result.Configuration.GKE.TCPXOInterfaces {
				mapping = append(mapping, map[string]any{"interfaceName": entry.InterfaceName, "network": entry.Network})
			}
			configuration["gke"] = map[string]any{"tcpxoInterfaces": mapping}
		}
		hydrated["configuration"] = configuration
	}

	if len(result.Constraints) > 0 {
		hydrated["constraints"] = constraintEntries(result.Constraints)
	}

	if validation := hydrateValidation(result.Validation); len(validation) > 0 {
		hydrated["validation"] = validation
	}

	components := make(map[string]any, len(result.ComponentRefs))
	for _, ref := range result.ComponentRefs {
		comp := map[string]any{
			hydratedNameKey: ref.Name,
			"type":          string(ref.Type),
			"source":        ref.Source,
		}

		if ref.Namespace != "" {
			comp["namespace"] = ref.Namespace
		}
		// Expose the chart the component actually deploys: a source-only
		// Helm ref falls back to the component name (EffectiveChart, the
		// deployers' rule), so components.<name>.chart resolves for every
		// deployable external chart. Manifest-only Helm refs and Kustomize
		// refs stay chartless; a raw Chart on a non-external ref (rejected
		// by coherence, but query also serves directly-constructed results)
		// is surfaced as-is rather than hidden.
		switch {
		case ref.HasExternalChart():
			comp["chart"] = ref.EffectiveChart()
		case ref.Chart != "":
			comp["chart"] = ref.Chart
		}
		if ref.Version != "" {
			comp["version"] = ref.Version
		}
		if ref.Tag != "" {
			comp["tag"] = ref.Tag
		}
		if ref.Path != "" {
			comp["path"] = ref.Path
		}
		if len(ref.DependencyRefs) > 0 {
			comp["dependencyRefs"] = ref.DependencyRefs
		}

		values, err := result.GetValuesForComponentWithContext(ctx, ref.Name)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				fmt.Sprintf("failed to hydrate values for component %q", ref.Name))
		}
		// The values a query returns are the ones a caller deploys.
		ResolveTunedAccelerator(ref.Name, values)
		if len(values) > 0 {
			comp["values"] = values
		}

		components[ref.Name] = comp
	}
	hydrated["components"] = components

	return hydrated, nil
}

// Select walks a dot-path selector against a hydrated map and returns
// the value at that path. Returns ErrCodeNotFound for invalid paths.
// An empty selector returns the entire map.
func Select(hydrated map[string]any, selector string) (any, error) {
	selector = strings.TrimPrefix(selector, ".")
	if selector == "" {
		return hydrated, nil
	}

	parts := strings.Split(selector, ".")
	var current any = hydrated

	for _, part := range parts {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, errors.New(errors.ErrCodeNotFound,
				fmt.Sprintf("selector %q: cannot descend into non-map value at %q", selector, part))
		}

		val, exists := m[part]
		if !exists {
			available := sortedKeys(m)
			return nil, errors.New(errors.ErrCodeNotFound,
				fmt.Sprintf("selector %q: key %q not found, available keys: %s", selector, part, strings.Join(available, ", ")))
		}
		current = val
	}

	return current, nil
}

// sortedKeys returns the keys of a map in sorted order.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
