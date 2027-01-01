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

package topology

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s/client"
	"aicr.run/pkg/measurement"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Collector collects node topology information (taints and labels) across all cluster nodes.
type Collector struct {
	ClientSet        kubernetes.Interface
	MaxNodesPerEntry int // 0 = use defaults.TopologyDefaultSampleNodes
	// MaxDistinctValues overrides defaults.TopologyMaxDistinctValues when > 0.
	MaxDistinctValues int
	// KubeconfigPath overrides the kubeconfig when ClientSet is unset.
	KubeconfigPath string
}

type taintID struct {
	Key    string
	Effect string
	Value  string
}

type labelID struct {
	Key   string
	Value string
}

type nodeSnapshot struct {
	name   string
	labels map[string]string
	taints []taintID
}

type collapsedLabelSummary struct {
	key              string
	nodeCount        int
	distinctValues   int
	minNodesPerValue int
	maxNodesPerValue int
}

type nodeGroup struct {
	id    string
	nodes []string
}

// Collect retrieves node topology by paginating through all nodes and aggregating
// taints and labels into a compact measurement representation.
func (c *Collector) Collect(ctx context.Context) (*measurement.Measurement, error) {
	slog.Info("collecting node topology information")

	ctx, cancel := context.WithTimeout(ctx, defaults.CollectorTopologyTimeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout, "topology collector context cancelled", err)
	}

	if err := c.getClient(); err != nil {
		slog.Warn("kubernetes client unavailable - returning empty topology measurement",
			slog.String("error", err.Error()))
		return emptyMeasurement(), nil
	}

	// Paginated node listing
	taints := make(map[taintID][]string)
	labels := make(map[labelID][]string)
	var nodes []nodeSnapshot
	nodeCount := 0
	continueToken := ""

	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeTimeout, "topology collection interrupted", err)
		}

		nodeList, err := c.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			Limit:    defaults.TopologyListPageSize,
			Continue: continueToken,
		})
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to list nodes", err)
		}

		for i := range nodeList.Items {
			node := &nodeList.Items[i]
			nodeCount++

			snap := nodeSnapshot{
				name:   node.Name,
				labels: node.Labels,
			}
			if len(node.Spec.Taints) > 0 {
				snap.taints = make([]taintID, 0, len(node.Spec.Taints))
			}

			for _, taint := range node.Spec.Taints {
				id := taintID{
					Key:    taint.Key,
					Effect: string(taint.Effect),
					Value:  taint.Value,
				}
				taints[id] = append(taints[id], node.Name)
				snap.taints = append(snap.taints, id)
			}

			for k, v := range node.Labels {
				id := labelID{Key: k, Value: v}
				labels[id] = append(labels[id], node.Name)
			}
			nodes = append(nodes, snap)
		}

		continueToken = nodeList.Continue
		if continueToken == "" {
			break
		}
	}

	// Sort node lists for deterministic output
	for id := range taints {
		sort.Strings(taints[id])
	}
	for id := range labels {
		sort.Strings(labels[id])
	}

	maxDistinct := c.MaxDistinctValues
	if maxDistinct <= 0 {
		maxDistinct = defaults.TopologyMaxDistinctValues
	}
	effectiveMaxNodes := c.MaxNodesPerEntry
	if effectiveMaxNodes <= 0 {
		effectiveMaxNodes = defaults.TopologyDefaultSampleNodes
	}
	sampleCap := defaults.TopologyDefaultSampleNodes
	if c.MaxNodesPerEntry > 0 && c.MaxNodesPerEntry < sampleCap {
		sampleCap = c.MaxNodesPerEntry
	}

	normalLabels, collapsed, collapsedKeys := partitionLabels(labels, maxDistinct)
	groups, nodeToGroup := buildNodeGroups(nodes, collapsedKeys)
	labelGroups := groupsForReadings(normalLabels, nodeToGroup)
	taintGroups := groupsForReadings(taints, nodeToGroup)

	taintData := encodeTaints(taints, effectiveMaxNodes)
	labelData := encodeLabels(normalLabels, effectiveMaxNodes)
	taintItems := encodeTaintItems(taints, taintGroups, effectiveMaxNodes)
	labelItems := encodeLabelItems(normalLabels, collapsed, labelGroups, effectiveMaxNodes)
	groupItems := encodeGroupItems(groups, sampleCap)
	groupData := encodeGroupNodesData(nodes)

	// Counts come from the items, not the maps: folded keys collapse colliding
	// readings, so len(data) under-reports. Mirrors slinky-slurm.
	res := measurement.NewMeasurement(measurement.TypeNodeTopology).
		WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("summary").
				Set("node-count", measurement.Int(nodeCount)).
				Set("taint-count", measurement.Int(len(taintItems))).
				Set("label-count", measurement.Int(len(labelItems))).
				Set("group-count", measurement.Int(len(groupItems))),
		).
		WithSubtype(measurement.Subtype{Name: "taint", Data: taintData, Items: taintItems}).
		WithSubtype(measurement.Subtype{Name: "label", Data: labelData, Items: labelItems}).
		WithSubtype(measurement.Subtype{Name: "group", Data: groupData, Items: groupItems}).
		Build()

	slog.Info("node topology collection complete",
		slog.Int("nodes", nodeCount),
		slog.Int("taints", len(taintItems)),
		slog.Int("labels", len(labelItems)),
		slog.Int("groups", len(groupItems)),
		slog.Int("collapsed_keys", len(collapsed)))

	return res, nil
}

// partitionLabels splits labels into low-cardinality readings (distinct values
// <= maxDistinct) and collapsed summaries (distinct values > maxDistinct).
func partitionLabels(
	labels map[labelID][]string,
	maxDistinct int,
) (normal map[labelID][]string, collapsed []collapsedLabelSummary, collapsedKeys map[string]bool) {

	byKey := make(map[string][]labelID)
	for id := range labels {
		byKey[id.Key] = append(byKey[id.Key], id)
	}

	normal = make(map[labelID][]string, len(labels))
	collapsedKeys = make(map[string]bool)

	for key, ids := range byKey {
		if len(ids) <= maxDistinct {
			for _, id := range ids {
				normal[id] = labels[id]
			}
			continue
		}
		collapsedKeys[key] = true
		total := 0
		minNodes := len(labels[ids[0]])
		maxNodes := minNodes
		for _, id := range ids {
			n := len(labels[id])
			total += n
			if n < minNodes {
				minNodes = n
			}
			if n > maxNodes {
				maxNodes = n
			}
		}
		collapsed = append(collapsed, collapsedLabelSummary{
			key:              key,
			nodeCount:        total,
			distinctValues:   len(ids),
			minNodesPerValue: minNodes,
			maxNodesPerValue: maxNodes,
		})
	}

	sort.Slice(collapsed, func(i, j int) bool {
		return collapsed[i].key < collapsed[j].key
	})
	return normal, collapsed, collapsedKeys
}

// assignGroupIDs maps each group signature to its ID: "g-" plus the first
// groupIDPrefixLen hex characters of its hash, or "g-" plus the full hash for
// every signature whose prefix is shared with a different signature.
func assignGroupIDs(sigHash map[string]string) map[string]string {
	prefixCount := make(map[string]int, len(sigHash))
	for _, full := range sigHash {
		prefixCount[full[:groupIDPrefixLen]]++
	}
	ids := make(map[string]string, len(sigHash))
	for sig, full := range sigHash {
		if prefixCount[full[:groupIDPrefixLen]] > 1 {
			ids[sig] = "g-" + full
			continue
		}
		ids[sig] = "g-" + full[:groupIDPrefixLen]
	}
	return ids
}

// buildNodeGroups partitions nodes into groups sharing identical low-cardinality
// labels and taints, assigning each group a deterministic hash-based ID.
func buildNodeGroups(nodes []nodeSnapshot, collapsedKeys map[string]bool) ([]nodeGroup, map[string]string) {
	if len(nodes) == 0 {
		return nil, nil
	}

	bySig := make(map[string][]string)
	sigHash := make(map[string]string)

	for _, n := range nodes {
		sig := nodeSignature(n, collapsedKeys)
		bySig[sig] = append(bySig[sig], n.name)
		if _, ok := sigHash[sig]; !ok {
			sum := sha256.Sum256([]byte(sig))
			sigHash[sig] = hex.EncodeToString(sum[:])
		}
	}

	groupIDs := assignGroupIDs(sigHash)
	groups := make([]nodeGroup, 0, len(bySig))
	nodeToGroup := make(map[string]string, len(nodes))
	for sig, memberNodes := range bySig {
		sort.Strings(memberNodes)
		id := groupIDs[sig]
		groups = append(groups, nodeGroup{id: id, nodes: memberNodes})
		for _, name := range memberNodes {
			nodeToGroup[name] = id
		}
	}

	sort.Slice(groups, func(i, j int) bool {
		return groups[i].id < groups[j].id
	})
	return groups, nodeToGroup
}

const groupIDPrefixLen = 12

// nodeSignature returns a canonical, collision-free string encoding of a node's
// non-collapsed labels and taints.
func nodeSignature(n nodeSnapshot, collapsedKeys map[string]bool) string {
	var b strings.Builder
	b.WriteString("L\x00")
	if len(n.labels) > 0 {
		keys := make([]string, 0, len(n.labels))
		for k := range n.labels {
			if !collapsedKeys[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := n.labels[k]
			fmt.Fprintf(&b, "%d:%s=%d:%s\x00", len(k), k, len(v), v)
		}
	}
	b.WriteString("T\x00")
	if len(n.taints) > 0 {
		ts := make([]taintID, len(n.taints))
		copy(ts, n.taints)
		sort.Slice(ts, func(i, j int) bool {
			if ts[i].Key != ts[j].Key {
				return ts[i].Key < ts[j].Key
			}
			if ts[i].Effect != ts[j].Effect {
				return ts[i].Effect < ts[j].Effect
			}
			return ts[i].Value < ts[j].Value
		})
		for _, t := range ts {
			fmt.Fprintf(&b, "%d:%s|%d:%s|%d:%s\x00", len(t.Key), t.Key, len(t.Effect), t.Effect, len(t.Value), t.Value)
		}
	}
	return b.String()
}

// groupsForReadings returns the sorted distinct group IDs for each reading.
func groupsForReadings[K comparable](readings map[K][]string, nodeToGroup map[string]string) map[K][]string {
	out := make(map[K][]string, len(readings))
	for id, memberNodes := range readings {
		seen := make(map[string]struct{})
		var gids []string
		for _, name := range memberNodes {
			gid, ok := nodeToGroup[name]
			if !ok {
				continue
			}
			if _, dup := seen[gid]; dup {
				continue
			}
			seen[gid] = struct{}{}
			gids = append(gids, gid)
		}
		sort.Strings(gids)
		out[id] = gids
	}
	return out
}

// encodeTaints converts aggregated taint data into measurement readings.
// Format: "effect|value|node1,node2,..."
// Keys are disambiguated with ".Effect" suffix when the same taint key has multiple effects.
func encodeTaints(taints map[taintID][]string, maxNodes int) map[string]measurement.Reading {
	// Detect keys needing disambiguation (same key, different effects)
	keyEffects := make(map[string]int)
	for id := range taints {
		keyEffects[id.Key]++
	}

	data := make(map[string]measurement.Reading, len(taints))
	for id, nodes := range taints {
		mapKey := id.Key
		nodeStr := formatNodeList(nodes, maxNodes)
		if keyEffects[id.Key] > 1 {
			// Effect is encoded in the key suffix — omit from value
			mapKey = id.Key + "." + id.Effect
			data[mapKey] = measurement.Str(fmt.Sprintf("%s|%s", id.Value, nodeStr))
		} else {
			data[mapKey] = measurement.Str(fmt.Sprintf("%s|%s|%s", id.Effect, id.Value, nodeStr))
		}
	}
	return data
}

// encodeLabels converts aggregated label data into measurement readings.
// Format: "value|node1,node2,..."
// Keys are disambiguated with ".value" suffix when the same label key has multiple distinct values.
func encodeLabels(labels map[labelID][]string, maxNodes int) map[string]measurement.Reading {
	// Detect keys needing disambiguation (same key, different values)
	keyValues := make(map[string]int)
	for id := range labels {
		keyValues[id.Key]++
	}

	data := make(map[string]measurement.Reading, len(labels))
	for id, nodes := range labels {
		mapKey := id.Key
		if keyValues[id.Key] > 1 {
			mapKey = id.Key + "." + id.Value
		}
		nodeStr := formatNodeList(nodes, maxNodes)
		data[mapKey] = measurement.Str(fmt.Sprintf("%s|%s", id.Value, nodeStr))
	}
	return data
}

// Item field names, kebab-case to match the k8s slinky-slurm subtype and the
// existing summary keys. Placement follows measurement-api.md: context
// identifies a record, data is measured or counted.
const (
	itemCtxKey     = "key"
	itemCtxValue   = "value"
	itemCtxEffect  = "effect"
	itemCtxGroupID = "id"

	itemDataNodeCount        = "node-count"
	itemDataNodeList         = "node-list"
	itemDataNodeRef          = "node-list-ref"
	itemDataTruncated        = "truncated"
	itemDataGroups           = "groups"
	itemDataSampleNodes      = "sample-nodes"
	itemDataCollapsed        = "collapsed"
	itemDataDistinctValues   = "distinct-values"
	itemDataMinNodesPerValue = "min-nodes-per-value"
	itemDataMaxNodesPerValue = "max-nodes-per-value"
)

// labelMapKeys replays encodeLabels' folding rule, returning the data map key
// each reading writes to. Two readings sharing one key are the collision the
// folded encoding cannot represent: its entry can describe only one of them,
// so neither may reference it.
func labelMapKeys(labels map[labelID][]string) map[labelID]string {
	keyValues := make(map[string]int, len(labels))
	for id := range labels {
		keyValues[id.Key]++
	}
	out := make(map[labelID]string, len(labels))
	for id := range labels {
		if keyValues[id.Key] > 1 {
			out[id] = id.Key + "." + id.Value
			continue
		}
		out[id] = id.Key
	}
	return out
}

// taintMapKeys replays encodeTaints' folding rule. See labelMapKeys.
func taintMapKeys(taints map[taintID][]string) map[taintID]string {
	keyEffects := make(map[string]int, len(taints))
	for id := range taints {
		keyEffects[id.Key]++
	}
	out := make(map[taintID]string, len(taints))
	for id := range taints {
		if keyEffects[id.Key] > 1 {
			out[id] = id.Key + "." + id.Effect
			continue
		}
		out[id] = id.Key
	}
	return out
}

// refCounts counts how many readings fold onto each data map key.
func refCounts[K comparable](mapKeys map[K]string) map[string]int {
	out := make(map[string]int, len(mapKeys))
	for _, mk := range mapKeys {
		out[mk]++
	}
	return out
}

// encodeLabelItems renders one ItemEntry per aggregated label reading and one
// summary ItemEntry per collapsed high-cardinality key, keeping key and value
// in separate fields so the collision encodeLabels cannot avoid (#2003) is
// structurally impossible.
//
// Sorted by (key, value): pkg/diff compares Items positionally.
func encodeLabelItems(
	labels map[labelID][]string,
	collapsed []collapsedLabelSummary,
	labelGroups map[labelID][]string,

	maxNodes int,
) []measurement.ItemEntry {

	if len(labels) == 0 && len(collapsed) == 0 {
		return nil
	}

	mapKeys := labelMapKeys(labels)
	counts := refCounts(mapKeys)

	items := make([]measurement.ItemEntry, 0, len(labels)+len(collapsed))
	for id, nodes := range labels {
		data := membershipData(nodes, maxNodes, mapKeys[id], counts)
		if gids := labelGroups[id]; len(gids) > 0 {
			data[itemDataGroups] = measurement.Str(strings.Join(gids, ","))
		}
		items = append(items, measurement.ItemEntry{
			Context: map[string]string{
				itemCtxKey:   id.Key,
				itemCtxValue: id.Value,
			},
			Data: data,
		})
	}
	for _, s := range collapsed {
		items = append(items, measurement.ItemEntry{
			Context: map[string]string{
				itemCtxKey: s.key,
			},
			Data: map[string]measurement.Reading{
				itemDataCollapsed:        measurement.Bool(true),
				itemDataNodeCount:        measurement.Int(s.nodeCount),
				itemDataDistinctValues:   measurement.Int(s.distinctValues),
				itemDataMinNodesPerValue: measurement.Int(s.minNodesPerValue),
				itemDataMaxNodesPerValue: measurement.Int(s.maxNodesPerValue),
			},
		})
	}

	sort.Slice(items, func(i, j int) bool {
		ki, kj := items[i].Context[itemCtxKey], items[j].Context[itemCtxKey]
		if ki != kj {
			return ki < kj
		}
		return items[i].Context[itemCtxValue] < items[j].Context[itemCtxValue]
	})
	return items
}

// encodeTaintItems renders one ItemEntry per aggregated taint reading. It also
// closes a second collision: encodeTaints counts entries per key but
// disambiguates with effect, so two taints sharing both synthesize one map key.
func encodeTaintItems(
	taints map[taintID][]string,
	taintGroups map[taintID][]string,
	maxNodes int,
) []measurement.ItemEntry {

	if len(taints) == 0 {
		return nil
	}

	ids := make([]taintID, 0, len(taints))
	for id := range taints {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].Key != ids[j].Key {
			return ids[i].Key < ids[j].Key
		}
		if ids[i].Effect != ids[j].Effect {
			return ids[i].Effect < ids[j].Effect
		}
		return ids[i].Value < ids[j].Value
	})

	mapKeys := taintMapKeys(taints)
	counts := refCounts(mapKeys)

	items := make([]measurement.ItemEntry, 0, len(ids))
	for _, id := range ids {
		nodes := taints[id]
		data := membershipData(nodes, maxNodes, mapKeys[id], counts)
		if gids := taintGroups[id]; len(gids) > 0 {
			data[itemDataGroups] = measurement.Str(strings.Join(gids, ","))
		}
		items = append(items, measurement.ItemEntry{
			Context: map[string]string{
				itemCtxKey:    id.Key,
				itemCtxValue:  id.Value,
				itemCtxEffect: id.Effect,
			},
			Data: data,
		})
	}
	return items
}

// encodeGroupNodesData records every cluster node name once under group.data.nodes
// so downstream redaction (e.g. CNCF submission aliasing) can scrub every real
// node name even when per-reading node lists are capped and high-cardinality
// hostname labels are collapsed. The group subtype is dropped by snapshot
// redaction, so these names never cross the publication boundary.
func encodeGroupNodesData(nodes []nodeSnapshot) map[string]measurement.Reading {
	if len(nodes) == 0 {
		return nil
	}
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.name)
	}
	sort.Strings(names)
	return map[string]measurement.Reading{
		"nodes": measurement.Str(strings.Join(names, ",")),
	}
}

// encodeGroupItems renders one ItemEntry per stable node group.
func encodeGroupItems(groups []nodeGroup, sampleCap int) []measurement.ItemEntry {
	if len(groups) == 0 {
		return nil
	}
	items := make([]measurement.ItemEntry, 0, len(groups))
	for _, g := range groups {
		sample := g.nodes
		if sampleCap > 0 && len(sample) > sampleCap {
			sample = sample[:sampleCap]
		}
		items = append(items, measurement.ItemEntry{
			Context: map[string]string{
				itemCtxGroupID: g.id,
			},
			Data: map[string]measurement.Reading{
				itemDataNodeCount:   measurement.Int(len(g.nodes)),
				itemDataSampleNodes: measurement.Str(strings.Join(sample, ",")),
			},
		})
	}
	return items
}

// membershipData renders one reading's node membership. When the reading is
// the only one folding onto mapKey, the data entry describes it exactly, so
// the item references that entry instead of repeating the names — the node
// lists dominate snapshot size and are otherwise written twice. A reading
// sharing mapKey keeps its own copy, because the shared entry can describe
// only one of them and which one is not predictable.
func membershipData(nodes []string, maxNodes int, mapKey string, counts map[string]int) map[string]measurement.Reading {
	if counts[mapKey] != 1 {
		return nodeListData(nodes, maxNodes)
	}
	return map[string]measurement.Reading{
		itemDataNodeCount: measurement.Int(len(nodes)),
		itemDataNodeRef:   measurement.Str(mapKey),
		itemDataTruncated: measurement.Bool(maxNodes > 0 && len(nodes) > maxNodes),
	}
}

// nodeListData renders one reading's node membership. node-count is the true
// pre-truncation total and truncated states the fact outright, replacing the
// regex probe Data requires (#2002).
func nodeListData(nodes []string, maxNodes int) map[string]measurement.Reading {
	truncated := maxNodes > 0 && len(nodes) > maxNodes
	return map[string]measurement.Reading{
		itemDataNodeCount: measurement.Int(len(nodes)),
		itemDataNodeList:  measurement.Str(formatNodeList(nodes, maxNodes)),
		itemDataTruncated: measurement.Bool(truncated),
	}
}

// truncatedNodeListRE matches the suffix formatNodeList appends when a node
// list is truncated. Kept next to formatNodeList so the format and its
// detector cannot drift apart; consumers that must fail closed on truncated
// membership lists (pkg/constraints' node-set form, issue #1755) call
// IsTruncatedNodeList instead of re-encoding this knowledge. A structured
// marker is tracked in #2002.
var truncatedNodeListRE = regexp.MustCompile(`\(\+(\d+) more\)$`)

// IsTruncatedNodeList reports whether an encoded node list carries the
// truncation suffix formatNodeList appends under --max-nodes-per-entry.
func IsTruncatedNodeList(nodes string) bool {
	return truncatedNodeListRE.MatchString(nodes)
}

// truncatedNodeListRemainder returns the N from the "(+N more)" suffix, and
// whether the suffix is present and parsable. N plus the names still rendered
// is the pre-truncation total, so a decoder can check a declared node-count
// against the list rather than merely against its length.
func truncatedNodeListRemainder(nodes string) (n int, marked bool, err error) {
	m := truncatedNodeListRE.FindStringSubmatch(nodes)
	if m == nil {
		return 0, false, nil
	}
	n, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		// The suffix matched but its count does not fit an int. Reporting
		// "no marker" would let the list read as complete, so the caller is
		// told the list is marked and unreadable.
		return 0, true, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("node list truncation marker %q is not a usable count", m[1]))
	}
	return n, true, nil
}

// formatNodeList joins sorted node names with commas, optionally truncating.
func formatNodeList(nodes []string, maxNodes int) string {
	if maxNodes > 0 && len(nodes) > maxNodes {
		truncated := nodes[:maxNodes]
		remaining := len(nodes) - maxNodes
		return strings.Join(truncated, ",") + fmt.Sprintf(" (+%d more)", remaining)
	}
	return strings.Join(nodes, ",")
}

// emptyMeasurement returns a NodeTopology measurement with all subtypes empty.
func emptyMeasurement() *measurement.Measurement {
	empty := make(map[string]measurement.Reading)
	return measurement.NewMeasurement(measurement.TypeNodeTopology).
		WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("summary").
				Set("node-count", measurement.Int(0)).
				Set("taint-count", measurement.Int(0)).
				Set("label-count", measurement.Int(0)).
				Set("group-count", measurement.Int(0)),
		).
		WithSubtype(measurement.Subtype{Name: "taint", Data: empty}).
		WithSubtype(measurement.Subtype{Name: "label", Data: empty}).
		WithSubtype(measurement.Subtype{Name: "group"}).
		Build()
}

// getClient initializes the Kubernetes client if not already set.
func (c *Collector) getClient() error {
	if c.ClientSet != nil {
		return nil
	}

	var err error
	c.ClientSet, _, err = client.GetKubeClientWithConfig(c.KubeconfigPath)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to get kubernetes client")
	}

	return nil
}
