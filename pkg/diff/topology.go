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

package diff

import (
	"context"
	"maps"
	"sort"
	"strings"

	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/measurement"
)

// NodeTopology carries every label and taint reading twice: as items, and as
// the legacy folded data map. Diffing both halves makes an aicr upgrade look
// like cluster drift, because a snapshot captured by an older build has no
// items at all and every field of every item reads as added.
const (
	topologySummarySubtype = "summary"
	topologyLabelSubtype   = "label"
	topologyTaintSubtype   = "taint"
	topologyGroupSubtype   = "group"

	topologyLabelCountKey = "label-count"
	topologyTaintCountKey = "taint-count"
	topologyGroupCountKey = "group-count"
)

// alignTopologyEncoding returns copies of base and target reduced to the one
// representation both carry, so a comparison reports cluster change rather
// than encoding change. Inputs are not modified.
//
// Per subtype: when both sides carry items, data is dropped — items are the
// authoritative record, and the folded map is not even stable between runs of
// one build, since a key collision resolves by Go map iteration order. When
// both sides carry node groups, per-node list fields are stripped from
// group-bearing label and taint items, while each group's node-count is
// compared, so diff reports group-level configuration changes. When either side
// predates groups, the group subtype
// and groups field are dropped so upgrades are not reported as drift. When
// either side predates items, items are dropped instead and the summary count
// is restated over the folded map, which is the basis the older build used.
func alignTopologyEncoding(
	ctx context.Context,
	base, target *measurement.Measurement,
) (*measurement.Measurement, *measurement.Measurement, error) {

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if base == nil || target == nil {
		return base, target, nil
	}
	if base.Type != measurement.TypeNodeTopology || target.Type != measurement.TypeNodeTopology {
		return base, target, nil
	}

	baseIdx, indexErr := indexSubtypes(ctx, base.Subtypes)
	if indexErr != nil {
		return nil, nil, indexErr
	}
	targetIdx, indexErr := indexSubtypes(ctx, target.Subtypes)
	if indexErr != nil {
		return nil, nil, indexErr
	}

	baseHasGroups := topology.HasGroups(baseIdx[topologyGroupSubtype])
	targetHasGroups := topology.HasGroups(targetIdx[topologyGroupSubtype])
	bothHaveGroups := baseHasGroups && targetHasGroups
	mixedGroups := baseHasGroups != targetHasGroups

	plan := map[string]subtypePlan{}
	for subtype, countKey := range map[string]string{
		topologyLabelSubtype: topologyLabelCountKey,
		topologyTaintSubtype: topologyTaintCountKey,
	} {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		b, t := baseIdx[subtype], targetIdx[subtype]
		if b == nil || t == nil {
			continue
		}
		baseHas, targetHas := len(b.Items) > 0, len(t.Items) > 0
		switch {
		case baseHas && targetHas:
			// Items are the richer record. When both sides carry groups, compare
			// at group level; when only one side carries groups, compare (context,
			// node-count) and reduce per-value items for keys the other side
			// collapsed so an unchanged cluster does not report encoding drift.
			var collapsedKeys map[string]bool
			if mixedGroups && subtype == topologyLabelSubtype {
				collapsedKeys = unionCollapsedLabelKeys(b, t)
			}
			plan[subtype] = subtypePlan{
				hydrate:        !bothHaveGroups && !mixedGroups,
				dropData:       true,
				groupLevel:     bothHaveGroups,
				mixedGroupMode: mixedGroups,
				collapsedKeys:  collapsedKeys,
				countKey:       countKey,
			}
		case baseHas != targetHas:
			// One side predates items. Drop items and compare the folded map.
			// Exclude collision-ambiguous keys and keys collapsed on the item side.
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			withItems := itemSide(b, t)
			_, ambiguous, hydrateErr := topology.HydrateItems(withItems)
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, nil, contextErr
			}
			skip := collapsedDataSkipKeys(b, t, withItems)
			if hydrateErr == nil {
				for k := range ambiguous {
					skip[k] = true
				}
			}
			plan[subtype] = subtypePlan{dropItems: true, countKey: countKey, skipKeys: skip}
		}
		// Neither carries items: one vintage, nothing to reconcile. Restating
		// the count here would mask a corrupted one rather than report it.
	}
	if len(plan) == 0 && !bothHaveGroups && !mixedGroups {
		return base, target, nil
	}

	alignedBase, alignErr := alignMeasurement(ctx, base, plan, bothHaveGroups, mixedGroups)
	if alignErr != nil {
		return nil, nil, alignErr
	}
	alignedTarget, alignErr := alignMeasurement(ctx, target, plan, bothHaveGroups, mixedGroups)
	if alignErr != nil {
		return nil, nil, alignErr
	}
	for subtype, p := range plan {
		if p.dropItems {
			alignCappedFoldedReadings(alignedBase, alignedTarget, subtype)
		}
	}
	return alignedBase, alignedTarget, nil
}

// alignCappedFoldedReadings makes a capped folded reading compare equal to the
// complete reading of the same entry on the other side when the capped names
// are the complete list's sorted prefix and the shown names plus the "(+N
// more)" count equal the complete total. Any other difference is left intact
// so real drift is still reported. Used when one side predates items, where
// the comparison falls back to the folded data map.
func alignCappedFoldedReadings(base, target *measurement.Measurement, subtype string) {
	bd := cloneSubtypeData(base, subtype)
	td := cloneSubtypeData(target, subtype)
	if bd == nil || td == nil {
		return
	}
	for k, bv := range bd {
		tv, ok := td[k]
		if !ok || bv == nil || tv == nil {
			continue
		}
		bs, ts := bv.String(), tv.String()
		if bs == ts {
			continue
		}
		switch {
		case cappedMatchesComplete(bs, ts):
			bd[k] = tv
		case cappedMatchesComplete(ts, bs):
			td[k] = bv
		}
	}
}

// cloneSubtypeData returns a shallow copy of the named subtype's Data map and
// installs the copy on m, so later replacements never modify the caller's
// snapshot. m must already be an aligned copy, not the caller's measurement.
func cloneSubtypeData(m *measurement.Measurement, subtype string) map[string]measurement.Reading {
	if m == nil {
		return nil
	}
	for i := range m.Subtypes {
		if m.Subtypes[i].Name == subtype {
			if m.Subtypes[i].Data == nil {
				return nil
			}
			m.Subtypes[i].Data = maps.Clone(m.Subtypes[i].Data)
			return m.Subtypes[i].Data
		}
	}
	return nil
}

// cappedMatchesComplete reports whether capped is a truncated node list whose
// shown names are the sorted prefix of the complete list in full, and whose
// shown count plus withheld count equals the complete total. The value (and
// taint effect) prefix before the final "|" must be identical.
func cappedMatchesComplete(capped, full string) bool {
	ci := strings.LastIndex(capped, "|")
	fi := strings.LastIndex(full, "|")
	if ci < 0 || fi < 0 || capped[:ci] != full[:fi] {
		return false
	}
	cList, fList := capped[ci+1:], full[fi+1:]
	shown, hidden, marked := foldedTruncation(cList)
	if !marked {
		return false
	}
	if _, _, fMarked := foldedTruncation(fList); fMarked {
		return false
	}
	shownNames := splitFoldedNodes(shown)
	fullNames := splitFoldedNodes(fList)
	if len(shownNames)+hidden != len(fullNames) || len(shownNames) > len(fullNames) {
		return false
	}
	sortedFull := append([]string(nil), fullNames...)
	sort.Strings(sortedFull)
	for i, n := range shownNames {
		if sortedFull[i] != n {
			return false
		}
	}
	return true
}

// foldedTruncation splits a folded node list into its shown names and the
// withheld count from a trailing "(+N more)" marker.
func foldedTruncation(list string) (shown string, hidden int, marked bool) {
	if !strings.HasSuffix(list, " more)") {
		return list, 0, false
	}
	i := strings.LastIndex(list, " (+")
	if i < 0 {
		return list, 0, false
	}
	num := list[i+3 : len(list)-len(" more)")]
	n := 0
	if num == "" {
		return list, 0, false
	}
	for _, ch := range num {
		if ch < '0' || ch > '9' {
			return list, 0, false
		}
		n = n*10 + int(ch-'0')
	}
	if n <= 0 {
		return list, 0, false
	}
	return list[:i], n, true
}

func splitFoldedNodes(list string) []string {
	if list == "" {
		return nil
	}
	return strings.Split(list, ",")
}

// subtypePlan is how one subtype is reduced before comparison.
type subtypePlan struct {
	hydrate        bool            // resolve referenced node lists into the items
	dropData       bool            // compare items only
	dropItems      bool            // compare the folded map only
	groupLevel     bool            // compare group IDs rather than per-node lists/counts
	mixedGroupMode bool            // compare (context, node-count) across group/pre-group boundary
	collapsedKeys  map[string]bool // label keys collapsed on either side in mixed-group mode
	countKey       string          // summary count to restate over folded map or reduced items
	skipKeys       map[string]bool // folded keys too ambiguous or collapsed to compare safely
}

// itemSide returns whichever subtype carries items.
func itemSide(a, b *measurement.Subtype) *measurement.Subtype {
	if len(a.Items) > 0 {
		return a
	}
	return b
}

// alignMeasurement copies m with the topology subtypes reduced as directed.
func alignMeasurement(
	ctx context.Context,
	m *measurement.Measurement,
	plan map[string]subtypePlan,
	bothHaveGroups, mixedGroups bool,
) (*measurement.Measurement, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := *m
	out.Subtypes = make([]measurement.Subtype, 0, len(m.Subtypes))
	for _, st := range m.Subtypes {
		if mixedGroups && st.Name == topologyGroupSubtype {
			continue
		}
		out.Subtypes = append(out.Subtypes, st)
	}

	folded := map[string]int{}
	for i := range out.Subtypes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st := &out.Subtypes[i]
		if bothHaveGroups && st.Name == topologyGroupSubtype {
			st.Data = nil
			st.Items = stripGroupSamples(st.Items)
			continue
		}
		p, ok := plan[st.Name]
		if !ok {
			continue
		}
		if p.hydrate {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if items, _, err := topology.HydrateItems(st); err == nil {
				st.Items = items
			} else {
				p.dropData = false // keep data when hydration fails
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if p.groupLevel {
			st.Items = stripPerNodeFields(st.Items)
		}
		if p.mixedGroupMode {
			st.Items = alignMixedGroupItems(st.Items, p.collapsedKeys)
			if len(p.collapsedKeys) > 0 && p.countKey != "" {
				folded[p.countKey] = len(st.Items)
			}
		}
		if p.dropData {
			st.Data = nil
		}
		if p.dropItems {
			st.Items = nil
		}
		if len(p.skipKeys) > 0 && st.Data != nil {
			data := make(map[string]measurement.Reading, len(st.Data))
			for k, v := range st.Data {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if !p.skipKeys[k] {
					data[k] = v
				}
			}
			st.Data = data
		}
		if p.dropItems && p.countKey != "" {
			folded[p.countKey] = len(st.Data)
		}
	}
	if len(folded) == 0 && !mixedGroups {
		return &out, nil
	}

	for i := range out.Subtypes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st := &out.Subtypes[i]
		if st.Name != topologySummarySubtype || st.Data == nil {
			continue
		}
		data := make(map[string]measurement.Reading, len(st.Data))
		for k, v := range st.Data {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if mixedGroups && k == topologyGroupCountKey {
				continue
			}
			data[k] = v
		}
		for key, count := range folded {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, ok := data[key]; ok {
				data[key] = measurement.Int(count)
			}
		}
		st.Data = data
	}
	return &out, nil
}

// stripPerNodeFields removes per-node count and sample-list fields from
// group-bearing label/taint items so diff compares group-level configuration.
// Collapsed summary items have no groups field and are kept intact.
func stripPerNodeFields(items []measurement.ItemEntry) []measurement.ItemEntry {
	if len(items) == 0 {
		return items
	}
	out := make([]measurement.ItemEntry, len(items))
	for i, item := range items {
		if _, hasGroups := item.Data["groups"]; !hasGroups {
			out[i] = item
			continue
		}
		data := make(map[string]measurement.Reading, len(item.Data))
		for k, v := range item.Data {
			switch k {
			case "node-count", "node-list", "node-list-ref", "truncated":
				continue
			}
			data[k] = v
		}
		out[i] = measurement.ItemEntry{Context: item.Context, Data: data}
	}
	return out
}

// stripGroupSamples reduces group subtype items to their group ID and
// node-count, dropping only sample-nodes. Keeping node-count means nodes
// moving between existing groups are reported as drift, while a renamed or
// reordered sample list is not.
func stripGroupSamples(items []measurement.ItemEntry) []measurement.ItemEntry {
	if len(items) == 0 {
		return items
	}
	out := make([]measurement.ItemEntry, len(items))
	for i, item := range items {
		data := make(map[string]measurement.Reading, 1)
		if v, ok := item.Data["node-count"]; ok {
			data["node-count"] = v
		}
		out[i] = measurement.ItemEntry{Context: item.Context, Data: data}
	}
	return out
}

// unionCollapsedLabelKeys returns all label keys collapsed on either side.
func unionCollapsedLabelKeys(a, b *measurement.Subtype) map[string]bool {
	out := topology.CollapsedLabelKeys(a)
	for k := range topology.CollapsedLabelKeys(b) {
		out[k] = true
	}
	return out
}

// collapsedDataSkipKeys returns folded data keys belonging to label keys that
// are collapsed on the item-bearing side, except the collapsed key itself and any distinct literal key that still has
// its own non-collapsed entry in withItems.Data.
func collapsedDataSkipKeys(a, b, withItems *measurement.Subtype) map[string]bool {
	collapsed := topology.CollapsedLabelKeys(withItems)
	skip := map[string]bool{}
	if len(collapsed) == 0 {
		return skip
	}
	// The collapsed key itself is never skipped. A pre-items baseline holds it
	// only when that label was single-valued or another label folded onto it,
	// never for the collapsed key's own per-value entries, so a difference
	// there is real drift. A surviving entry on the item-bearing side (for
	// example label "rack" with value "zone" when label "rack.zone" is
	// collapsed) stays comparable as well.
	for _, st := range []*measurement.Subtype{a, b} {
		if st == nil {
			continue
		}
		for dk := range st.Data {
			if _, literal := withItems.Data[dk]; literal {
				continue
			}
			for k := range collapsed {
				if strings.HasPrefix(dk, k+".") {
					skip[dk] = true
					break
				}
			}
		}
	}
	return skip
}

// alignMixedGroupItems reduces items for cross-encoding (pre-group vs group)
// comparison: non-collapsed items retain only (context, node-count) so capped
// node lists compare equal to complete ones, and per-value items for keys
// collapsed on the other side are aggregated into the same collapsed summary.
func alignMixedGroupItems(items []measurement.ItemEntry, collapsedKeys map[string]bool) []measurement.ItemEntry {
	if len(items) == 0 {
		return items
	}
	type acc struct {
		nodeCount int
		distinct  int
		minPer    int
		maxPer    int
	}
	byCollapsed := map[string]*acc{}
	out := make([]measurement.ItemEntry, 0, len(items))
	for _, item := range items {
		if r, ok := item.Data["collapsed"]; ok && r != nil {
			if b, isBool := r.Any().(bool); isBool && b {
				out = append(out, item)
				continue
			}
		}
		key := item.Context["key"]
		if collapsedKeys[key] {
			n := itemNodeCount(item)
			a := byCollapsed[key]
			if a == nil {
				byCollapsed[key] = &acc{nodeCount: n, distinct: 1, minPer: n, maxPer: n}
			} else {
				a.nodeCount += n
				a.distinct++
				if n < a.minPer {
					a.minPer = n
				}
				if n > a.maxPer {
					a.maxPer = n
				}
			}
			continue
		}
		data := make(map[string]measurement.Reading, len(item.Data))
		for k, v := range item.Data {
			switch k {
			case "groups", "node-list", "node-list-ref", "truncated":
				continue
			}
			data[k] = v
		}
		out = append(out, measurement.ItemEntry{Context: item.Context, Data: data})
	}
	if len(byCollapsed) > 0 {
		for k, a := range byCollapsed {
			out = append(out, measurement.ItemEntry{
				Context: map[string]string{"key": k},
				Data: map[string]measurement.Reading{
					"collapsed":           measurement.Bool(true),
					"node-count":          measurement.Int(a.nodeCount),
					"distinct-values":     measurement.Int(a.distinct),
					"min-nodes-per-value": measurement.Int(a.minPer),
					"max-nodes-per-value": measurement.Int(a.maxPer),
				},
			})
		}
		sort.Slice(out, func(i, j int) bool {
			ki, kj := out[i].Context["key"], out[j].Context["key"]
			if ki != kj {
				return ki < kj
			}
			return out[i].Context["value"] < out[j].Context["value"]
		})
	}
	return out
}

func itemNodeCount(item measurement.ItemEntry) int {
	r, ok := item.Data["node-count"]
	if !ok || r == nil {
		return 0
	}
	switch v := r.Any().(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
