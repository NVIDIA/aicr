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

package component

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

// ApplyMapOverrides applies overrides to a map[string]any using dot-notation
// paths. Paths are applied shallowest-first, then lexicographically, so
// overlapping inputs have a deterministic result. Intermediate maps are
// created as needed; an existing non-map ancestor is rejected.
func ApplyMapOverrides(target map[string]any, overrides map[string]string) error {
	if target == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "target map cannot be nil")
	}

	if len(overrides) == 0 {
		return nil
	}

	var errs []string
	for _, path := range sortedOverridePaths(overrides) {
		value := overrides[path]
		if err := setMapValueByPath(target, path, value); err != nil {
			errs = append(errs, fmt.Sprintf("%s=%s: %v", path, value, err))
		}
	}

	if len(errs) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("failed to apply map overrides: %s", strings.Join(errs, "; ")))
	}

	return nil
}

// ApplyTypedOverrides applies structured (--set-json / --set-file) overrides
// to target using dot-notation paths. For each path, a map value is
// deep-merged into any existing map at that path (so partial object overrides
// compose with recipe/base values); every other value kind — scalar or list —
// replaces what is at the path. Values are deep-copied so the override source
// is never aliased into target. Intermediate path segments that exist but are
// not maps are an error (strict mode), matching ApplyMapOverrides.
//
// Paths are applied shallowest-first (by segment count, then lexicographically)
// rather than in Go's randomized map-iteration order. This makes the result
// deterministic when two paths overlap by prefix — e.g. "driver.env" (an
// object) and "driver.env.HTTPS_PROXY" (a scalar): the parent object is merged
// first, then the deeper, more-specific override lands last and wins. Without
// the sort, the apply order — and thus the bundle output — would vary run to
// run, violating the project's "same inputs -> same outputs" guarantee.
func ApplyTypedOverrides(target map[string]any, overrides map[string]any) error {
	if target == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "target map cannot be nil")
	}

	if len(overrides) == 0 {
		return nil
	}

	var errs []string
	for _, path := range sortedOverridePaths(overrides) {
		if err := mergeTypedValueByPath(target, path, overrides[path]); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", path, err))
		}
	}

	if len(errs) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("failed to apply typed overrides: %s", strings.Join(errs, "; ")))
	}

	return nil
}

// sortedOverridePaths returns the override paths ordered shallowest-first by
// dot-separated segment count, breaking ties lexicographically. A path that is
// a strict dot-prefix of another always has fewer segments, so it is always
// applied before the path that extends it. This makes overlapping-path merges
// deterministic: compatible descendants apply last, while a non-map ancestor
// consistently blocks them.
func sortedOverridePaths[T any](overrides map[string]T) []string {
	paths := make([]string, 0, len(overrides))
	for path := range overrides {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool {
		di, dj := strings.Count(paths[i], "."), strings.Count(paths[j], ".")
		if di != dj {
			return di < dj
		}
		return paths[i] < paths[j]
	})
	return paths
}

// mergeTypedValueByPath resolves the parent map for a dot-notation path
// (creating intermediate maps as needed) and merges value at the final key:
// map-into-map deep-merges, everything else replaces (deep-copied).
//
// A map value is always routed through mergeAnyMap — even when there is no
// existing map at the key — so its explicit-null delete semantics apply
// uniformly. A bare DeepCopyAny would instead store a `null` child verbatim
// (rendering `key: null` rather than dropping it) when the destination is
// absent, contradicting the documented "null deletes the key" behavior.
func mergeTypedValueByPath(target map[string]any, path string, value any) error {
	parent, key, err := getOrCreateNestedMap(target, path, true)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "failed to resolve override path", err)
	}

	if srcMap, srcIsMap := value.(map[string]any); srcIsMap {
		if dstMap, dstIsMap := parent[key].(map[string]any); dstIsMap {
			mergeAnyMap(dstMap, srcMap)
			return nil
		}
		// No existing map at the key: merge into a fresh map so null-valued
		// keys are dropped rather than stored as literal nulls.
		clean := make(map[string]any, len(srcMap))
		mergeAnyMap(clean, srcMap)
		parent[key] = clean
		return nil
	}

	parent[key] = serializer.DeepCopyAny(value)
	return nil
}

// mergeAnyMap recursively merges src into dst: nested maps merge key-by-key,
// all other values (scalars, slices) replace and are deep-copied, and a nil
// src value deletes the key. Mirrors the recipe overlay merge semantics so
// --set-json object overrides compose the same way inline recipe overrides do.
func mergeAnyMap(dst, src map[string]any) {
	for k, sv := range src {
		if sv == nil {
			delete(dst, k)
			continue
		}
		if svMap, ok := sv.(map[string]any); ok {
			if dvMap, ok := dst[k].(map[string]any); ok {
				mergeAnyMap(dvMap, svMap)
				continue
			}
			// No existing map at the key: merge into a fresh map (rather than
			// deep-copying verbatim) so nested null-valued keys are dropped
			// instead of stored as literal nulls — matching the top-level
			// behavior in mergeTypedValueByPath and the documented "null
			// deletes the key" semantics at every depth.
			clean := make(map[string]any, len(svMap))
			mergeAnyMap(clean, svMap)
			dst[k] = clean
			continue
		}
		dst[k] = serializer.DeepCopyAny(sv)
	}
}

// getOrCreateNestedMap traverses a dot-separated path in a nested map,
// creating intermediate maps as needed, and returns the parent map
// and the final key. When strict is true, returns an error if an
// intermediate path segment exists but is not a map. When strict is
// false, non-map values are silently replaced with new maps.
func getOrCreateNestedMap(m map[string]any, path string, strict bool) (map[string]any, string, error) {
	parts := strings.Split(path, ".")
	current := m

	for _, part := range parts[:len(parts)-1] {
		if next, ok := current[part]; ok {
			if nextMap, ok := next.(map[string]any); ok {
				current = nextMap
			} else if strict {
				return nil, "", errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("path segment %q exists but is not a map (type: %T)", part, next))
			} else {
				newMap := make(map[string]any)
				current[part] = newMap
				current = newMap
			}
		} else {
			newMap := make(map[string]any)
			current[part] = newMap
			current = newMap
		}
	}

	return current, parts[len(parts)-1], nil
}

// setMapValueByPath sets a value in a nested map using dot-notation path.
// Creates nested maps as needed. Converts string values to bools when appropriate.
func setMapValueByPath(target map[string]any, path, value string) error {
	parent, key, err := getOrCreateNestedMap(target, path, true)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "failed to resolve override path", err)
	}

	parent[key] = ConvertMapValue(value)

	return nil
}

// ConvertMapValue converts a string value to an appropriate Go type.
// Handles bools ("true"/"false") and numbers (int64, float64).
// Returns the original string if no conversion applies.
func ConvertMapValue(value string) any {
	// Try bool conversion
	if value == StrTrue {
		return true
	}
	if value == StrFalse {
		return false
	}

	// Try integer conversion
	if i, err := strconv.ParseInt(value, 10, 64); err == nil {
		return i
	}

	// Try float conversion
	if f, err := strconv.ParseFloat(value, 64); err == nil {
		return f
	}

	// Return as string
	return value
}

// ApplyNodeSelectorOverrides applies node selector overrides to a values map.
// If nodeSelector is non-empty, it sets or merges with the existing nodeSelector field.
// The function applies to the specified paths in the values map (e.g., "nodeSelector", "webhook.nodeSelector").
func ApplyNodeSelectorOverrides(values map[string]any, nodeSelector map[string]string, paths ...string) {
	if len(nodeSelector) == 0 || values == nil {
		return
	}

	// Default to top-level "nodeSelector" if no paths specified
	if len(paths) == 0 {
		paths = []string{"nodeSelector"}
	}

	for _, path := range paths {
		setNodeSelectorAtPath(values, nodeSelector, path)
	}
}

// setNodeSelectorAtPath sets the node selector at the specified dot-notation path.
func setNodeSelectorAtPath(values map[string]any, nodeSelector map[string]string, path string) {
	parent, key, _ := getOrCreateNestedMap(values, path, false)

	// Set the node selector - convert map[string]string to map[string]any
	nsMap := make(map[string]any, len(nodeSelector))
	for k, v := range nodeSelector {
		nsMap[k] = v
	}
	parent[key] = nsMap
}

// ApplyTolerationsOverrides applies toleration overrides to a values map.
// If tolerations is non-empty, it sets or replaces the existing tolerations field.
// The function applies to the specified paths in the values map (e.g., "tolerations", "webhook.tolerations").
// Duplicate entries in tolerations are written once.
func ApplyTolerationsOverrides(values map[string]any, tolerations []corev1.Toleration, paths ...string) {
	if len(tolerations) == 0 || values == nil {
		return
	}

	paths = tolerationPathsOrDefault(paths)

	// Convert tolerations to YAML-friendly format
	tolList := TolerationsToPodSpec(tolerations)

	for _, path := range paths {
		setTolerationsAtPath(values, tolList, path)
	}
}

// AppendTolerationsOverrides appends CLI tolerations to whatever list is
// already at each path, instead of replacing it. Used when a recipe overlay
// has populated the path with a non-empty list (e.g., bcm.yaml's BCM-master
// `controller.tolerations`): the overlay's intent is "ALSO tolerate these",
// not "use only these", so the CLI flag's tolerations must augment the
// overlay list rather than clobber it.
//
// If the path is absent or holds an empty/non-slice value, the behavior is
// identical to ApplyTolerationsOverrides (CLI tolerations become the full
// list at the path). An entry already present at the path is not appended
// again.
func AppendTolerationsOverrides(values map[string]any, tolerations []corev1.Toleration, paths ...string) {
	if len(tolerations) == 0 || values == nil {
		return
	}
	paths = tolerationPathsOrDefault(paths)
	tolList := TolerationsToPodSpec(tolerations)
	for _, path := range paths {
		appendTolerationsAtPath(values, tolList, path)
	}
}

// tolerationPathsOrDefault returns paths, or the top-level "tolerations" key
// when none are declared.
func tolerationPathsOrDefault(paths []string) []string {
	if len(paths) == 0 {
		return []string{"tolerations"}
	}
	return paths
}

// SharedTolerationPaths returns the paths declared under both the system and
// accelerated tolerationPaths, in system order and without repeats. A workload
// registered this way (nfd worker, aws-ebs-csi-driver node) must run on every
// node, so it receives SharedTolerations rather than one tier overwriting the
// other (#3135).
func SharedTolerationPaths(system, accelerated []string) []string {
	if len(system) == 0 || len(accelerated) == 0 {
		return nil
	}
	acc := make(map[string]struct{}, len(accelerated))
	for _, p := range accelerated {
		acc[p] = struct{}{}
	}
	seen := make(map[string]struct{}, len(system))
	var shared []string
	for _, p := range system {
		if _, ok := acc[p]; !ok {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		shared = append(shared, p)
	}
	return shared
}

// SharedTolerations returns what a path declared under both tiers receives.
// With no accelerated list the system list is returned as given. Otherwise
// keyed system entries come first and the accelerated list follows: the CLI
// and API default an unset system flag to tolerate-all, and carrying that onto
// a path whose accelerated list the user restricted would widen it to every
// taint.
func SharedTolerations(system, accelerated []corev1.Toleration) []corev1.Toleration {
	if len(accelerated) == 0 {
		return system
	}
	return append(keyedTolerations(system), accelerated...)
}

// keyedTolerations drops keyless entries.
func keyedTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	var keyed []corev1.Toleration
	for _, t := range tolerations {
		if t.Key != "" {
			keyed = append(keyed, t)
		}
	}
	return keyed
}

// appendTolerationsAtPath appends tolerations to the slice at the given
// dot-notation path. If the path is missing or not a slice, the path is set
// to the new tolerations list (i.e. identical to setTolerationsAtPath in
// that case).
func appendTolerationsAtPath(values map[string]any, tolerations []map[string]any, path string) {
	parent, key, _ := getOrCreateNestedMap(values, path, false)

	existing, _ := parent[key].([]any)
	parent[key] = dedupTolerationEntries(existing, tolerations)
}

// setTolerationsAtPath sets the tolerations at the specified dot-notation path.
func setTolerationsAtPath(values map[string]any, tolerations []map[string]any, path string) {
	parent, key, _ := getOrCreateNestedMap(values, path, false)
	parent[key] = dedupTolerationEntries(nil, tolerations)
}

// dedupTolerationEntries returns existing followed by the additions whose
// identity is not already present in existing or earlier in additions.
// Existing entries are never removed or reordered. The result is a fresh
// []any so each value path gets its own list.
func dedupTolerationEntries(existing []any, additions []map[string]any) []any {
	seen := make(map[string]struct{}, len(additions))
	for _, e := range existing {
		if k := tolerationEntryKey(e); k != "" {
			seen[k] = struct{}{}
		}
	}
	out := make([]any, 0, len(existing))
	out = append(out, existing...)
	for _, a := range additions {
		k := tolerationEntryKey(a)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, a)
	}
	return out
}

// tolerationEntryKey returns a canonical identity for a toleration entry so
// equal tolerations compare equal whether they came from TolerationsToPodSpec
// (map[string]any, int64 seconds) or a YAML decode (map[any]any, float64
// seconds). An omitted operator is Equal and an omitted value is "", as the
// scheduler reads them. Non-map entries get "" and are never deduplicated.
func tolerationEntryKey(entry any) string {
	var m map[string]any
	switch x := entry.(type) {
	case map[string]any:
		m = x
	case map[any]any:
		m = make(map[string]any, len(x))
		for k, v := range x {
			m[fmt.Sprint(k)] = v
		}
	default:
		return ""
	}
	operator, ok := m["operator"]
	if !ok || operator == nil || operator == "" {
		operator = string(corev1.TolerationOpEqual)
	}
	value, ok := m["value"]
	if !ok || value == nil {
		value = ""
	}
	return fmt.Sprintf("%v|%v|%v|%v|%v", m["key"], operator, value, m["effect"], m["tolerationSeconds"])
}

// TolerationsToPodSpec converts a slice of corev1.Toleration to a YAML-friendly format.
// This format matches what Kubernetes expects in pod specs and Helm values.
func TolerationsToPodSpec(tolerations []corev1.Toleration) []map[string]any {
	result := make([]map[string]any, 0, len(tolerations))

	for _, t := range tolerations {
		tolMap := make(map[string]any)

		// Only include non-empty fields to keep YAML clean
		if t.Key != "" {
			tolMap["key"] = t.Key
		}
		if t.Operator != "" {
			tolMap["operator"] = string(t.Operator)
		}
		if t.Value != "" {
			tolMap["value"] = t.Value
		}
		if t.Effect != "" {
			tolMap["effect"] = string(t.Effect)
		}
		if t.TolerationSeconds != nil {
			tolMap["tolerationSeconds"] = *t.TolerationSeconds
		}

		result = append(result, tolMap)
	}

	return result
}

// navigateParent walks target along path's parent segments without mutating
// the map. Returns (parent, finalKey, true) when every intermediate segment
// resolves to a nested map, or (nil, "", false) if any intermediate is
// missing or exists but is not a map. The final segment is not looked up —
// callers read, write, or delete it themselves.
func navigateParent(target map[string]any, path string) (map[string]any, string, bool) {
	parts := strings.Split(path, ".")
	current := target
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part]
		if !ok {
			return nil, "", false
		}
		nextMap, ok := next.(map[string]any)
		if !ok {
			return nil, "", false
		}
		current = nextMap
	}
	return current, parts[len(parts)-1], true
}

// GetValueByPath retrieves a value from a nested map using dot-notation path.
// Returns the value and true if found, or nil and false if any path segment is missing.
func GetValueByPath(target map[string]any, path string) (any, bool) {
	parent, key, ok := navigateParent(target, path)
	if !ok {
		return nil, false
	}
	val, ok := parent[key]
	return val, ok
}

// RemoveValueByPath removes a value from a nested map at the given dot-notation path.
// Returns true if the value existed and was removed, false otherwise.
func RemoveValueByPath(target map[string]any, path string) bool {
	parent, key, ok := navigateParent(target, path)
	if !ok {
		return false
	}
	if _, exists := parent[key]; !exists {
		return false
	}
	delete(parent, key)
	return true
}

// SetValueByPath sets a value in a nested map at the given dot-notation path,
// creating intermediate maps as needed. Non-map intermediate segments are
// replaced with new maps (permissive mode).
func SetValueByPath(target map[string]any, path string, value any) {
	parent, key, _ := getOrCreateNestedMap(target, path, false)
	parent[key] = value
}

// SplitDynamicValues splits values for a deployer that hands the dynamic
// paths to the operator in a separate, install-time values source. static is a
// copy of values without those paths, and dynamic holds each path at the value
// it had. missing lists, once each and parents first, the paths that had no
// value.
//
// A missing path is an empty string in dynamic, so that the install-time
// source names it. There are two exceptions. One with a missing path below it
// is a map holding that path. One under a dynamic value that is not a map is
// left out, because setting it would replace that value.
//
// The result does not depend on the order of dynamicPaths. values is not
// modified, and the results share no map[string]any or []any with it or with
// each other.
func SplitDynamicValues(values map[string]any, dynamicPaths []string) (static, dynamic map[string]any, missing []string) {
	static = DeepCopyMap(values)
	dynamic = make(map[string]any)

	// Parents first: a child's empty string is then added inside its parent's
	// value or empty string, instead of being replaced by it.
	paths := slices.Clone(dynamicPaths)
	slices.SortFunc(paths, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(a, "."), strings.Count(b, ".")), cmp.Compare(a, b))
	})
	for _, path := range slices.Compact(paths) {
		val, found := GetValueByPath(values, path)
		if !found {
			missing = append(missing, path)
			continue
		}
		RemoveValueByPath(static, path)
		SetValueByPath(dynamic, path, serializer.DeepCopyAny(val))
	}

	// dynamic holds only values at this point, so a blocked path lies under
	// one that is not a map.
	var named []string
	for _, path := range missing {
		if _, state := recipe.ValueAtPath(dynamic, path); state != recipe.PathBlocked {
			named = append(named, path)
		}
	}
	for _, path := range named {
		SetValueByPath(dynamic, path, "")
	}
	return static, dynamic, missing
}

// nodeSelectorToMatchExpressions converts a map of node selectors to matchExpressions format.
// This format is used by some CRDs like Skyhook that use label selector syntax.
// Each key=value pair becomes a matchExpression with operator "In" and single value.
func nodeSelectorToMatchExpressions(nodeSelector map[string]string) []map[string]any {
	if len(nodeSelector) == 0 {
		return nil
	}

	result := make([]map[string]any, 0, len(nodeSelector))
	for key, value := range nodeSelector {
		expr := map[string]any{
			"key":      key,
			"operator": "In",
			"values":   []string{value},
		}
		result = append(result, expr)
	}

	return result
}
