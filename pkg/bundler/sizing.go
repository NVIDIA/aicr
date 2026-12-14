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

package bundler

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer/argocdhelm"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/sizing"
)

// sizedField is one memory request or limit that sizing lowered.
type sizedField struct {
	Path string
	From string
	To   string
}

// sizingFileFor returns the component's registry sizing file, empty when it
// has none.
func sizingFileFor(provider recipe.DataProvider, componentName string) (string, error) {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load component registry for sizing")
	}
	comp := registry.Get(componentName)
	if comp == nil {
		return "", nil
	}
	return comp.Sizing.File, nil
}

// sizingPlan is how one component is sized in this bundle. A nil file means
// it is not sized. applied holds the fields lowered at generation time.
type sizingPlan struct {
	file       *sizing.File
	applied    []sizedField
	atInstall  bool
	recipeSets func(string) bool
}

// planSizing loads ref's sizing document and, unless ref is sized at install,
// sizes values at the bundle's node count. It loads nothing when no count is
// stated and ref is not sized at install.
func (b *DefaultBundler) planSizing(ctx context.Context, rr *recipe.RecipeResult, ref *recipe.ComponentRef,
	values map[string]any) (sizingPlan, error) {

	atInstall := b.sizedAtInstall(ref)
	n := b.Config.SizingNodeCount()
	if n <= 0 && !atInstall {
		return sizingPlan{}, nil
	}
	path, err := sizingFileFor(rr.DataProvider(), ref.Name)
	if err != nil || path == "" {
		return sizingPlan{}, err
	}
	sz, err := sizing.Load(ctx, rr.DataProvider(), ref.Name, path)
	if err != nil {
		return sizingPlan{}, err
	}
	p := sizingPlan{file: sz, atInstall: atInstall, recipeSets: recipeSetsPath(rr, ref)}
	if !atInstall {
		sets := b.getValueOverridesForComponent(ref.Name, rr.DataProvider())
		typed := b.getTypedValueOverridesForComponent(ref.Name, rr.DataProvider())
		dynamic := b.dynamicPathSetFor(ref.Name, rr.DataProvider())
		skip := func(path string) bool {
			return p.recipeSets(path) || overrideReaches(sets, path) || typedOverrideWrites(typed, path) ||
				overrideReaches(dynamic, path)
		}
		if p.applied, err = sizeComponent(ref, values, skip, sz, n); err != nil {
			return sizingPlan{}, err
		}
	}
	return p, nil
}

// finishSizing runs once every override is applied and fails when a
// resource sizing lowered ends with its request above its limit. Rows of a
// component sized at install follow buildRows. It reports whether sizing
// lowered a field, or for a component sized at install whether the row the
// bundle's own count selects lowers one.
func (b *DefaultBundler) finishSizing(p sizingPlan, ref *recipe.ComponentRef, values map[string]any,
	provider recipe.DataProvider) (bool, error) {

	if p.file == nil {
		return false, nil
	}
	if !p.atInstall {
		if err := checkRequestsWithinLimits(values, p.applied); err != nil {
			return false, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "memory request exceeds its limit at this node count after overrides", err,
				map[string]any{errCtxKeyComponent: ref.Name})
		}
		return len(p.applied) > 0, nil
	}
	rows, err := b.installRows(p, ref, values, provider)
	if err != nil {
		return false, err
	}
	for i := range rows {
		if b.Config.SizingNodeCount() <= rows[i].MaxNodes {
			return len(rows[i].Values) > 0, nil
		}
	}
	return false, nil
}

// installRows builds the argocd-helm rows of a component sized at install,
// leaving out every path an override or a --dynamic path reaches: the
// dynamic path's root value is merged after the row and would mask it.
func (b *DefaultBundler) installRows(p sizingPlan, ref *recipe.ComponentRef, values map[string]any,
	provider recipe.DataProvider) ([]argocdhelm.SizingRow, error) {

	sets := b.getValueOverridesForComponent(ref.Name, provider)
	typed := b.getTypedValueOverridesForComponent(ref.Name, provider)
	dynamic := b.dynamicPathSetFor(ref.Name, provider)
	skip := func(path string) bool {
		return p.recipeSets(path) || overrideReaches(sets, path) || typedOverrideWrites(typed, path) ||
			overrideReaches(dynamic, path)
	}
	return buildRows(ref, values, skip, p.file, b.Config.SizingNodeCount())
}

// installSizing returns the rows of every component in componentValues that
// is sized at install.
func (b *DefaultBundler) installSizing(ctx context.Context, rr *recipe.RecipeResult,
	componentValues map[string]map[string]any) (map[string][]argocdhelm.SizingRow, error) {

	out := make(map[string][]argocdhelm.SizingRow)
	for i := range rr.ComponentRefs {
		ref := &rr.ComponentRefs[i]
		values, ok := componentValues[ref.Name]
		if !ok || !b.sizedAtInstall(ref) {
			continue
		}
		p, err := b.planSizing(ctx, rr, ref, values)
		if err != nil {
			return nil, err
		}
		if p.file == nil {
			continue
		}
		rows, err := b.installRows(p, ref, values, rr.DataProvider())
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			out[ref.Name] = rows
		}
	}
	return out, nil
}

// sizedAtInstall reports whether ref is sized from the argocd-helm root value
// deployer.sizing.nodeCount instead of --nodes. Only an upstream chart that is not
// vendored reads its values from static/ at install; every other component
// bakes them at generation time.
func (b *DefaultBundler) sizedAtInstall(ref *recipe.ComponentRef) bool {
	return b.Config.Deployer() == config.DeployerArgoCDHelm && !b.Config.VendorCharts() && ref.HasExternalChart()
}

// sizeComponent sizes ref's resolved values at the bundle's node count and
// returns the fields it lowered.
func sizeComponent(ref *recipe.ComponentRef, values map[string]any, skip func(string) bool,
	sz *sizing.File, n int) ([]sizedField, error) {

	applied, err := applySizing(values, skip, sz, n)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "failed to size component memory", err,
			map[string]any{errCtxKeyComponent: ref.Name})
	}
	for _, a := range applied {
		slog.Info("sized memory from node count",
			"component", ref.Name, "path", a.Path, "from", a.From, "to", a.To, "gpuNodes", n)
	}
	return applied, nil
}

// recipeSetsPath reports whether ref's inline overrides or its profile lock
// set reach path; sizing never writes such a path.
func recipeSetsPath(rr *recipe.RecipeResult, ref *recipe.ComponentRef) func(string) bool {
	locked := rr.EffectiveLockSet()[ref.Name]
	return func(path string) bool {
		return setsPathOrAncestor(ref.Overrides, path) || lockReaches(locked, path)
	}
}

// buildRows builds one row per tier bound for an argocd-helm
// component sized at install: each row holds the fields that tier lowers
// from the final values, skipping every path skip reaches. The row that
// count n selects must keep each request within its limit where it lowers
// either; any other row
// leaves out a limit that would undercut a request, so a bundle with no
// count builds whatever its overrides. Rows above the highest one that
// lowers something are dropped.
func buildRows(ref *recipe.ComponentRef, values map[string]any, skip func(string) bool,
	sz *sizing.File, n int) ([]argocdhelm.SizingRow, error) {

	var bounds []int
	for i := range sz.Resources {
		for j := range sz.Resources[i].Tiers {
			bounds = append(bounds, sz.Resources[i].Tiers[j].MaxNodes)
		}
	}
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)

	selected := -1
	if i, _ := slices.BinarySearch(bounds, n); n > 0 && i < len(bounds) {
		selected = bounds[i]
	}

	rows := make([]argocdhelm.SizingRow, 0, len(bounds))
	last := -1
	for _, bound := range bounds {
		merged := component.DeepCopyMap(values)
		applied, err := applySizing(merged, skip, sz, bound)
		if err != nil {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "failed to size component memory", err,
				map[string]any{errCtxKeyComponent: ref.Name})
		}
		if bound == selected {
			if err := checkRequestsWithinLimits(merged, applied); err != nil {
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("memory request exceeds its limit at %d GPU nodes (tier up to %d) after overrides", n, bound), err,
					map[string]any{errCtxKeyComponent: ref.Name})
			}
		} else {
			applied = dropUndercutLimits(applied, merged)
		}
		row := argocdhelm.SizingRow{MaxNodes: bound, Values: map[string]any{}}
		for _, a := range applied {
			component.SetValueByPath(row.Values, a.Path, a.To)
		}
		if len(applied) > 0 {
			last = len(rows)
		}
		rows = append(rows, row)
	}
	return rows[:last+1], nil
}

// dropUndercutLimits removes from applied each lowered limit that is below
// the memory request beside it in merged.
func dropUndercutLimits(applied []sizedField, merged map[string]any) []sizedField {
	const limitSuffix = "." + sizing.Limits + ".memory"
	return slices.DeleteFunc(applied, func(a sizedField) bool {
		base, isLimit := strings.CutSuffix(a.Path, limitSuffix)
		if !isLimit {
			return false
		}
		reqV, ok := component.GetValueByPath(merged, base+"."+sizing.Requests+".memory")
		if !ok {
			return false
		}
		req, reqErr := quantityOf(reqV)
		lim, limErr := quantityOf(a.To)
		return reqErr == nil && limErr == nil && req.Cmp(lim) > 0
	})
}

// applySizing lowers each memory request and limit the sizing document names
// to the tier covering n, writing min(resolved, tier). A field the values do
// not set, or set to null, is skipped, as is one skip reports.
func applySizing(values map[string]any, skip func(string) bool, sz *sizing.File, n int) ([]sizedField, error) {
	if sz == nil {
		return nil, nil
	}
	var applied []sizedField
	for i := range sz.Resources {
		r := &sz.Resources[i]
		tier, ok := r.TierFor(n)
		if !ok {
			continue
		}
		for _, f := range []struct {
			name string
			q    *sizing.Memory
		}{{sizing.Requests, tier.Requests}, {sizing.Limits, tier.Limits}} {
			if f.q == nil {
				continue
			}
			path := r.Path + "." + f.name + ".memory"
			if skip != nil && skip(path) {
				slog.Debug("sizing skipped a path set by the recipe or an override", "path", path)
				continue
			}
			existing, found := component.GetValueByPath(values, path)
			if !found || existing == nil {
				continue
			}
			cur, err := quantityOf(existing)
			if err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("sizing cannot compare %s: resolved value %v is not a quantity", path, existing), err)
			}
			want, err := resource.ParseQuantity(f.q.Memory)
			if err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "sizing tier quantity is not a quantity", err)
			}
			if want.Cmp(cur) >= 0 {
				continue
			}
			component.SetValueByPath(values, path, f.q.Memory)
			applied = append(applied, sizedField{Path: path, From: fmt.Sprint(existing), To: f.q.Memory})
		}
	}
	return applied, nil
}

// checkRequestsWithinLimits fails when a resource with a field in applied
// ends with its memory request above its limit after every override. A
// resource sizing left alone is not checked: its values are the caller's. A
// null on either side counts as unset: Helm drops the field.
func checkRequestsWithinLimits(values map[string]any, applied []sizedField) error {
	var checked []string
	for _, a := range applied {
		base, ok := strings.CutSuffix(a.Path, "."+sizing.Requests+".memory")
		if !ok {
			base, ok = strings.CutSuffix(a.Path, "."+sizing.Limits+".memory")
		}
		if !ok || slices.Contains(checked, base) {
			continue
		}
		checked = append(checked, base)
		reqV, hasReq := component.GetValueByPath(values, base+"."+sizing.Requests+".memory")
		limV, hasLim := component.GetValueByPath(values, base+"."+sizing.Limits+".memory")
		if !hasReq || !hasLim || reqV == nil || limV == nil {
			continue
		}
		req, reqErr := quantityOf(reqV)
		lim, limErr := quantityOf(limV)
		if reqErr != nil || limErr != nil {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s memory request %v or limit %v is not a quantity", base, reqV, limV))
		}
		if req.Cmp(lim) > 0 {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s memory request %v is above its limit %v at this node count; raise the limit or lower the request",
				base, reqV, limV))
		}
	}
	return nil
}

// quantityOf parses a values-file quantity; YAML gives a bare number as int
// or float64, which Kubernetes reads as bytes.
func quantityOf(v any) (resource.Quantity, error) {
	switch t := v.(type) {
	case string:
		return resource.ParseQuantity(t)
	case int:
		return *resource.NewQuantity(int64(t), resource.DecimalSI), nil
	case int64:
		return *resource.NewQuantity(t, resource.DecimalSI), nil
	case float64:
		return resource.ParseQuantity(strconv.FormatFloat(t, 'f', -1, 64))
	default:
		return resource.Quantity{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unsupported type %T", v))
	}
}

// setsPathOrAncestor reports whether m sets path, or replaces an ancestor of
// it with a non-map value.
func setsPathOrAncestor(m map[string]any, path string) bool {
	if len(m) == 0 {
		return false
	}
	for i := range len(path) {
		if path[i] != '.' {
			continue
		}
		if v, ok := component.GetValueByPath(m, path[:i]); ok {
			if _, isMap := v.(map[string]any); !isMap {
				return true
			}
		}
	}
	_, ok := component.GetValueByPath(m, path)
	return ok
}

// lockReaches reports whether a lock-set path intersects path.
func lockReaches(locked []string, path string) bool {
	for _, l := range locked {
		if recipe.PathsIntersect(l, path) {
			return true
		}
	}
	return false
}

// typedOverrideWrites reports whether a --set-json or --set-file override
// writes path. An object value at an ancestor deep-merges, so it writes path
// only when it sets the remaining keys or replaces one on the way; any other
// value at an ancestor, or a value at or below path, replaces it.
func typedOverrideWrites(typed map[string]any, path string) bool {
	for p, v := range typed {
		if !recipe.PathsIntersect(p, path) {
			continue
		}
		rest, isAncestor := strings.CutPrefix(path, p+".")
		if !isAncestor {
			return true
		}
		obj, isMap := v.(map[string]any)
		if !isMap {
			return true
		}
		if setsPathOrAncestor(obj, rest) {
			return true
		}
	}
	return false
}

// overrideReaches reports whether any override path in m is path, an
// ancestor of it, or a descendant of it.
func overrideReaches[V any](m map[string]V, path string) bool {
	for p := range m {
		if recipe.PathsIntersect(p, path) {
			return true
		}
	}
	return false
}
