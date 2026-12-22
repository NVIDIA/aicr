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
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/snapshotter"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

// topologySnap builds a NodeTopology measurement in one of the two encodings.
// withItems mirrors what a current build writes — both halves, with the
// summary count sized off the items. Without it the shape is what a build
// predating the item encoding wrote: the folded map only, counted by its size.
func topologySnap(labels map[string]string, items []measurement.ItemEntry, withItems bool) *snapshotter.Snapshot {
	data := make(map[string]measurement.Reading, len(labels))
	for k, v := range labels {
		data[k] = measurement.Str(v)
	}
	labelSt := measurement.Subtype{Name: "label", Data: data}
	count := len(data)
	if withItems {
		labelSt.Items = items
		count = len(items)
	}
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{
					"node-count":  measurement.Int(2),
					"label-count": measurement.Int(count),
				}},
				labelSt,
			},
		}},
	}
}

func labelItem(key, value, nodes string) measurement.ItemEntry {
	names := 0
	if nodes != "" {
		names = len(strings.Split(nodes, ","))
	}
	return measurement.ItemEntry{
		Context: map[string]string{"key": key, "value": value},
		Data: map[string]measurement.Reading{
			"node-count": measurement.Int(names),
			"node-list":  measurement.Str(nodes),
			"truncated":  measurement.Bool(false),
		},
	}
}

// refLabelItem builds a label item that references its node list from the data
// map rather than carrying it inline. dataKey must be the folded key that
// encodeLabels would produce for this reading, and must not be shared with any
// other reading (folds == 1), or the decoder will reject the reference.
func refLabelItem(key, value, dataKey string, count int) measurement.ItemEntry {
	return measurement.ItemEntry{
		Context: map[string]string{"key": key, "value": value},
		Data: map[string]measurement.Reading{
			"node-count":    measurement.Int(count),
			"node-list-ref": measurement.Str(dataKey),
			"truncated":     measurement.Bool(false),
		},
	}
}

// A cluster whose "zone" label carries two values, plus a distinct label named
// zone.us-west. The folded encoding collides those onto one key and reports
// two entries where there are three readings, so both halves differ between
// the vintages — the count as well as the presence of items.
func collidingCluster() (map[string]string, []measurement.ItemEntry) {
	folded := map[string]string{
		"zone.us-west": "true|gpu-a,gpu-b",
		"zone.us-east": "us-east|gpu-b",
	}
	items := []measurement.ItemEntry{
		labelItem("zone", "us-east", "gpu-b"),
		labelItem("zone", "us-west", "gpu-a"),
		labelItem("zone.us-west", "true", "gpu-a,gpu-b"),
	}
	return folded, items
}

// TestSnapshots_UpgradeIsNotDrift pins that capturing a baseline with an older
// aicr and a target with a current one reports no change for an unchanged
// cluster. Without this, every drift gate in CI fails the morning after an
// upgrade: compareItems sees zero items against N and reports every field of
// every item as added, and the summary counts disagree because the older build
// sized them off the folded map.
func TestSnapshots_UpgradeIsNotDrift(t *testing.T) {
	labels, items := collidingCluster()

	for _, tt := range []struct {
		name            string
		labels          map[string]string
		items           []measurement.ItemEntry
		baseHas, tgtHas bool
	}{
		{"upgrade", labels, items, false, true},
		// A rollback is the same problem mirrored, and must be as quiet.
		{"rollback", labels, items, true, false},
		{"same old version", labels, items, false, false},
		{"same new version", labels, items, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := Snapshots(
				topologySnap(tt.labels, tt.items, tt.baseHas),
				topologySnap(tt.labels, tt.items, tt.tgtHas),
			)
			if result.HasDrift() {
				t.Errorf("unchanged cluster reports drift across encodings: %v", paths(result))
			}
		})
	}
}

// TestSnapshots_RealChangeSurvivesAlignment is the other half: suppressing the
// encoding difference must not suppress the cluster difference. A gate that
// never fires is worse than one that fires spuriously.
func TestSnapshots_RealChangeSurvivesAlignment(t *testing.T) {
	labels, items := collidingCluster()

	changedLabels := map[string]string{}
	maps.Copy(changedLabels, labels)
	changedLabels["accelerator"] = "h100|gpu-a,gpu-b"
	changedItems := append(append([]measurement.ItemEntry{}, items...),
		labelItem("accelerator", "h100", "gpu-a,gpu-b"))

	for _, tt := range []struct {
		name            string
		baseHas, tgtHas bool
	}{
		{"both current", true, true},
		{"baseline predates items", false, true},
		{"target predates items", true, false},
		{"both predate items", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := Snapshots(
				topologySnap(labels, items, tt.baseHas),
				topologySnap(changedLabels, changedItems, tt.tgtHas),
			)
			if !result.HasDrift() {
				t.Error("a new label was not reported as drift")
			}
		})
	}
}

// TestSnapshots_AlignmentDoesNotMutateInputs pins that diffing is read-only.
// Callers reuse snapshots after comparing them — aicr diff renders the target
// afterwards — so dropping a half for comparison must not drop it for them.
func TestSnapshots_AlignmentDoesNotMutateInputs(t *testing.T) {
	labels, items := collidingCluster()
	base := topologySnap(labels, items, false)
	target := topologySnap(labels, items, true)

	_ = Snapshots(base, target)

	tgtLabel := target.Measurements[0].Subtypes[1]
	if len(tgtLabel.Items) != len(items) {
		t.Errorf("target lost %d items to the comparison", len(items)-len(tgtLabel.Items))
	}
	if len(tgtLabel.Data) != len(labels) {
		t.Errorf("target lost data entries to the comparison")
	}
	if got := target.Measurements[0].Subtypes[0].Data["label-count"]; got.String() != "3" {
		t.Errorf("target label-count = %s, want 3 — the restated value leaked into the input", got.String())
	}
}

// TestSnapshots_AlignmentIgnoresOtherMeasurements pins that the rule is scoped
// to NodeTopology. Other measurement types also carry items, and a one-sided
// item list there is a real difference rather than an encoding artifact.
func TestSnapshots_AlignmentIgnoresOtherMeasurements(t *testing.T) {
	withItems := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.Type("Network"),
			Subtypes: []measurement.Subtype{{
				Name:  "PF",
				Items: []measurement.ItemEntry{labelItem("name", "pf0", "")},
			}},
		}},
	}
	without := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type:     measurement.Type("Network"),
			Subtypes: []measurement.Subtype{{Name: "PF"}},
		}},
	}
	if !Snapshots(without, withItems).HasDrift() {
		t.Error("a one-sided item list outside NodeTopology must still report drift")
	}
}

// TestSnapshots_LegacyPairCountIsNotRestated pins that two snapshots of one
// vintage are compared as written. There is no encoding mismatch to reconcile,
// so a summary count that disagrees with the map is a real difference and must
// be reported rather than normalized away.
func TestSnapshots_LegacyPairCountIsNotRestated(t *testing.T) {
	labels, items := collidingCluster()
	base := topologySnap(labels, items, false)
	target := topologySnap(labels, items, false)
	target.Measurements[0].Subtypes[0].Data["label-count"] = measurement.Int(99)

	result := Snapshots(base, target)
	if !result.HasDrift() {
		t.Error("a corrupted label-count between two legacy snapshots was not reported")
	}
}

// TestSnapshots_ItemsAuthoritativeOverData pins the other half of the rule:
// when both sides carry items, the folded map is not compared at all. It is
// not merely redundant — encodeLabels resolves a key collision by Go map
// iteration order, so two runs of one build against an unchanged cluster can
// write different maps. Comparing it would report drift that no cluster
// change caused.
func TestSnapshots_ItemsAuthoritativeOverData(t *testing.T) {
	_, items := collidingCluster()

	withData := func(data map[string]string) *snapshotter.Snapshot {
		readings := make(map[string]measurement.Reading, len(data))
		for k, v := range data {
			readings[k] = measurement.Str(v)
		}
		return &snapshotter.Snapshot{
			Measurements: []*measurement.Measurement{{
				Type: measurement.TypeNodeTopology,
				Subtypes: []measurement.Subtype{
					{Name: "summary", Data: map[string]measurement.Reading{
						"label-count": measurement.Int(len(items)),
					}},
					{Name: "label", Data: readings, Items: items},
				},
			}},
		}
	}

	// Same three readings both times; only which one won the folded key differs.
	base := withData(map[string]string{
		"zone.us-west": "true|gpu-a,gpu-b",
		"zone.us-east": "us-east|gpu-b",
	})
	target := withData(map[string]string{
		"zone.us-west": "us-west|gpu-a",
		"zone.us-east": "us-east|gpu-b",
	})

	if result := Snapshots(base, target); result.HasDrift() {
		t.Errorf("collision flapping in the folded map was reported as drift: %v", paths(result))
	}

	// The converse: a genuine item difference must still surface.
	changed := withData(map[string]string{
		"zone.us-west": "true|gpu-a,gpu-b",
		"zone.us-east": "us-east|gpu-b",
	})
	changed.Measurements[0].Subtypes[1].Items = append(
		append([]measurement.ItemEntry{}, items...),
		labelItem("accelerator", "h100", "gpu-a"))
	if !Snapshots(base, changed).HasDrift() {
		t.Error("an added item was not reported as drift")
	}
}

// TestSnapshots_MixedVintageCollisionWinnerIsNotDrift pins that an upgrade or
// rollback of an unchanged collision cluster is silent even when the two
// snapshots captured different collision winners for the same key.
func TestSnapshots_MixedVintageCollisionWinnerIsNotDrift(t *testing.T) {
	labels, items := collidingCluster()

	// Same cluster; the other reading won the contested zone.us-west key.
	otherWinner := make(map[string]string, len(labels))
	maps.Copy(otherWinner, labels)
	otherWinner["zone.us-west"] = "us-west|gpu-a"

	for _, tt := range []struct {
		name            string
		baseHas, tgtHas bool
	}{
		{"upgrade", false, true},
		{"rollback", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := Snapshots(
				topologySnap(otherWinner, items, tt.baseHas),
				topologySnap(labels, items, tt.tgtHas),
			)
			if result.HasDrift() {
				t.Errorf("collision winner differing across vintages reported as drift: %v", paths(result))
			}
		})
	}
}

// TestSnapshots_HydratedItemsCompareMembership pins that node membership is
// still compared when both sides carry items. Referenced lists must be
// resolved first: comparing raw items would compare a reference string, so a
// node moving between labels would go unreported.
func TestSnapshots_HydratedItemsCompareMembership(t *testing.T) {
	labels, items := collidingCluster()

	moved := make([]measurement.ItemEntry, len(items))
	copy(moved, items)
	for i := range moved {
		if moved[i].Context["value"] == "us-east" {
			moved[i] = labelItem("zone", "us-east", "gpu-c")
		}
	}

	result := Snapshots(topologySnap(labels, items, true), topologySnap(labels, moved, true))
	if !result.HasDrift() {
		t.Error("a node moving between readings was not reported as drift")
	}
}

// TestSnapshots_HydrationResolvesReferences pins that node-list-ref items are
// resolved before comparison so that node membership changes are detected.
func TestSnapshots_HydrationResolvesReferences(t *testing.T) {
	// Single-value key: fold key == key, folds["accelerator"]==1, so the
	// encoder emits node-list-ref rather than node-list.
	dataKey := "accelerator"
	data := map[string]string{dataKey: "h100|gpu-a,gpu-b"}

	refItem := refLabelItem("accelerator", "h100", dataKey, 2)
	unchanged := []measurement.ItemEntry{refItem}

	changedData := map[string]string{dataKey: "h100|gpu-a"}
	changedItem := refLabelItem("accelerator", "h100", dataKey, 1)
	changed := []measurement.ItemEntry{changedItem}

	buildSnap := func(d map[string]string, its []measurement.ItemEntry) *snapshotter.Snapshot {
		readings := make(map[string]measurement.Reading, len(d))
		for k, v := range d {
			readings[k] = measurement.Str(v)
		}
		return &snapshotter.Snapshot{
			Measurements: []*measurement.Measurement{{
				Type: measurement.TypeNodeTopology,
				Subtypes: []measurement.Subtype{
					{Name: "summary", Data: map[string]measurement.Reading{
						"label-count": measurement.Int(len(its)),
					}},
					{Name: "label", Data: readings, Items: its},
				},
			}},
		}
	}

	if result := Snapshots(buildSnap(data, unchanged), buildSnap(data, unchanged)); result.HasDrift() {
		t.Errorf("identical reference items reported as drift: %v", paths(result))
	}
	if result := Snapshots(buildSnap(data, unchanged), buildSnap(changedData, changed)); !result.HasDrift() {
		t.Error("a node leaving a reference item was not reported as drift")
	}
}

func groupEncodedSnap(nodeCount int, sampleNodes, groupID, zoneVal string) *snapshotter.Snapshot {
	s := groupEncodedSnapWithoutData(nodeCount, sampleNodes, groupID, zoneVal)
	for i := range s.Measurements[0].Subtypes {
		if s.Measurements[0].Subtypes[i].Name == "group" {
			s.Measurements[0].Subtypes[i].Data = map[string]measurement.Reading{
				"nodes": measurement.Str(sampleNodes + ",gpu-04"),
			}
		}
	}
	return s
}

// withInlineLabelNodeLists switches every label item from node-list-ref to an
// inline node-list holding names, as the collector does for colliding readings.
func withInlineLabelNodeLists(s *snapshotter.Snapshot, names string) *snapshotter.Snapshot {
	for i := range s.Measurements[0].Subtypes {
		st := &s.Measurements[0].Subtypes[i]
		if st.Name != "label" {
			continue
		}
		for j := range st.Items {
			d := st.Items[j].Data
			if _, ref := d["node-list-ref"]; ref {
				delete(d, "node-list-ref")
				d["node-list"] = measurement.Str(names)
			}
		}
	}
	return s
}

func setInlineLabelNodeLists(s *snapshotter.Snapshot, names string) *snapshotter.Snapshot {
	for i := range s.Measurements[0].Subtypes {
		st := &s.Measurements[0].Subtypes[i]
		if st.Name != "label" {
			continue
		}
		for j := range st.Items {
			if _, ok := st.Items[j].Data["node-list"]; ok {
				st.Items[j].Data["node-list"] = measurement.Str(names)
			}
		}
	}
	return s
}

func groupEncodedSnapWithoutData(nodeCount int, sampleNodes, groupID, zoneVal string) *snapshotter.Snapshot {
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{
					"node-count":  measurement.Int(nodeCount),
					"label-count": measurement.Int(1),
					"group-count": measurement.Int(1),
				}},
				{
					Name: "label",
					Data: map[string]measurement.Reading{
						"zone": measurement.Str(zoneVal + "|" + sampleNodes),
					},
					Items: []measurement.ItemEntry{{
						Context: map[string]string{"key": "zone", "value": zoneVal},
						Data: map[string]measurement.Reading{
							"node-count":    measurement.Int(nodeCount),
							"node-list-ref": measurement.Str("zone"),
							"truncated":     measurement.Bool(false),
							"groups":        measurement.Str(groupID),
						},
					}},
				},
				{
					Name: "group",
					Items: []measurement.ItemEntry{{
						Context: map[string]string{"id": groupID},
						Data: map[string]measurement.Reading{
							"node-count":   measurement.Int(nodeCount),
							"sample-nodes": measurement.Str(sampleNodes),
						},
					}},
				},
			},
		}},
	}
}

func TestSnapshots_GroupDiffIgnoresNodeNamesAndDetectsGroupCountChange(t *testing.T) {
	base := withInlineLabelNodeLists(groupEncodedSnap(10, "gpu-01,gpu-02", "g-111111111111", "us-west-2a"), "gpu-01,gpu-02")
	renamed := withInlineLabelNodeLists(groupEncodedSnap(10, "gpu-07,gpu-08", "g-111111111111", "us-west-2a"), "gpu-07,gpu-08")
	for i := range renamed.Measurements[0].Subtypes {
		if renamed.Measurements[0].Subtypes[i].Name == "group" {
			renamed.Measurements[0].Subtypes[i].Data["nodes"] = measurement.Str("gpu-07,gpu-08,gpu-09")
		}
	}
	if res := Snapshots(base, renamed); res.HasDrift() {
		t.Errorf("renamed sample and group node lists reported label/group drift: %v", paths(res))
	}

	scaled := groupEncodedSnap(20, "gpu-01,gpu-03", "g-111111111111", "us-west-2a")
	// Keep summary.node-count aligned to isolate label/group drift check.
	scaled.Measurements[0].Subtypes[0].Data["node-count"] = measurement.Int(10)
	if res := Snapshots(base, scaled); !res.HasDrift() {
		t.Error("expected drift when a group's node-count changed")
	}

	changed := groupEncodedSnap(10, "gpu-01,gpu-02", "g-222222222222", "us-east-1a")
	if res := Snapshots(base, changed); !res.HasDrift() {
		t.Error("expected drift when group/label configuration changed")
	}
}

func TestSnapshots_GroupUpgradeIsNotDrift(t *testing.T) {
	preGroup := topologySnap(
		map[string]string{"zone": "us-west-2a|gpu-01,gpu-02"},
		[]measurement.ItemEntry{refLabelItem("zone", "us-west-2a", "zone", 2)},
		true,
	)
	withGroup := groupEncodedSnap(2, "gpu-01,gpu-02", "g-111111111111", "us-west-2a")

	if res := Snapshots(preGroup, withGroup); res.HasDrift() {
		t.Errorf("upgrade to group encoding reported drift: %v", paths(res))
	}
	if res := Snapshots(withGroup, preGroup); res.HasDrift() {
		t.Errorf("rollback from group encoding reported drift: %v", paths(res))
	}
}

func TestSnapshots_GroupUpgradeAboveCapAndCollapsedIsNotDrift(t *testing.T) {
	t.Parallel()

	const nodeCount = 70
	objs := make([]runtime.Object, 0, nodeCount)
	allNames := make([]string, 0, nodeCount)
	oldLabelData := map[string]measurement.Reading{}
	oldLabelItems := make([]measurement.ItemEntry, 0, nodeCount+2)

	for i := range nodeCount {
		name := fmt.Sprintf("gpu-node-%03d", i)
		allNames = append(allNames, name)
		objs = append(objs, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					"kubernetes.io/hostname": name,
					"kubernetes.io/os":       "linux",
					"nvidia.com/gpu.present": "true",
				},
			},
		})
		oldLabelData["kubernetes.io/hostname."+name] = measurement.Str(name + "|" + name)
		oldLabelItems = append(oldLabelItems, measurement.ItemEntry{
			Context: map[string]string{"key": "kubernetes.io/hostname", "value": name},
			Data: map[string]measurement.Reading{
				"node-count":    measurement.Int(1),
				"node-list-ref": measurement.Str("kubernetes.io/hostname." + name),
				"truncated":     measurement.Bool(false),
			},
		})
	}
	joined := strings.Join(allNames, ",")
	oldLabelData["kubernetes.io/os"] = measurement.Str("linux|" + joined)
	oldLabelData["nvidia.com/gpu.present"] = measurement.Str("true|" + joined)
	oldLabelItems = append(oldLabelItems,
		measurement.ItemEntry{
			Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
			Data: map[string]measurement.Reading{
				"node-count":    measurement.Int(nodeCount),
				"node-list-ref": measurement.Str("kubernetes.io/os"),
				"truncated":     measurement.Bool(false),
			},
		},
		measurement.ItemEntry{
			Context: map[string]string{"key": "nvidia.com/gpu.present", "value": "true"},
			Data: map[string]measurement.Reading{
				"node-count":    measurement.Int(nodeCount),
				"node-list-ref": measurement.Str("nvidia.com/gpu.present"),
				"truncated":     measurement.Bool(false),
			},
		},
	)

	oldSnap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{
					"node-count":  measurement.Int(nodeCount),
					"taint-count": measurement.Int(0),
					"label-count": measurement.Int(len(oldLabelItems)),
				}},
				{Name: "taint", Data: map[string]measurement.Reading{}},
				{Name: "label", Data: oldLabelData, Items: oldLabelItems},
			},
		}},
	}

	collector := &topology.Collector{ClientSet: fake.NewClientset(objs...)}
	newMeas, err := collector.Collect(t.Context())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	newSnap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{newMeas}}

	if res := Snapshots(oldSnap, newSnap); res.HasDrift() {
		t.Errorf("upgrade from pre-group 70-node snapshot reported drift: %v", paths(res))
	}
	if res := Snapshots(newSnap, oldSnap); res.HasDrift() {
		t.Errorf("rollback to pre-group 70-node snapshot reported drift: %v", paths(res))
	}

	// Mutating a node count must still report drift across the boundary.
	oldLabelItems[len(oldLabelItems)-1].Data["node-count"] = measurement.Int(nodeCount - 1)
	if res := Snapshots(oldSnap, newSnap); !res.HasDrift() {
		t.Error("changed node-count across upgrade boundary was not reported as drift")
	}
}

func TestSnapshots_DataOnlyToCollapsedUpgradeIsNotDrift(t *testing.T) {
	t.Parallel()

	oldData := map[string]string{"kubernetes.io/os": "linux|n1,n2"}
	for i := range 65 {
		v := fmt.Sprintf("h%02d", i)
		oldData["kubernetes.io/hostname."+v] = v + "|n" + v
	}
	oldSnap := topologySnap(oldData, nil, false)

	newSnap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{
					"node-count":  measurement.Int(2),
					"label-count": measurement.Int(2),
					"group-count": measurement.Int(1),
				}},
				{
					Name: "label",
					Data: map[string]measurement.Reading{
						"kubernetes.io/os": measurement.Str("linux|n1,n2"),
					},
					Items: []measurement.ItemEntry{
						{
							Context: map[string]string{"key": "kubernetes.io/hostname"},
							Data: map[string]measurement.Reading{
								"collapsed":           measurement.Bool(true),
								"node-count":          measurement.Int(65),
								"distinct-values":     measurement.Int(65),
								"min-nodes-per-value": measurement.Int(1),
								"max-nodes-per-value": measurement.Int(1),
							},
						},
						{
							Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
							Data: map[string]measurement.Reading{
								"node-count":    measurement.Int(2),
								"node-list-ref": measurement.Str("kubernetes.io/os"),
								"truncated":     measurement.Bool(false),
								"groups":        measurement.Str("g-1"),
							},
						},
					},
				},
				{
					Name: "group",
					Items: []measurement.ItemEntry{{
						Context: map[string]string{"id": "g-1"},
						Data: map[string]measurement.Reading{
							"node-count":   measurement.Int(2),
							"sample-nodes": measurement.Str("n1,n2"),
						},
					}},
				},
			},
		}},
	}

	if res := Snapshots(oldSnap, newSnap); res.HasDrift() {
		t.Errorf("data-only to collapsed upgrade reported drift: %v", paths(res))
	}
	if res := Snapshots(newSnap, oldSnap); res.HasDrift() {
		t.Errorf("collapsed to data-only rollback reported drift: %v", paths(res))
	}
}

func TestSnapshots_DataOnlyCappedReadingMatchesCompleteList(t *testing.T) {
	t.Parallel()

	names := make([]string, 0, 70)
	for i := range 70 {
		names = append(names, fmt.Sprintf("n%03d", i))
	}
	dataOnly := func(os string) *snapshotter.Snapshot {
		s := topologySnap(map[string]string{"kubernetes.io/os": os}, nil, false)
		s.Measurements[0].Subtypes[0].Data["node-count"] = measurement.Int(70)
		return s
	}
	withItems := func(os string) *snapshotter.Snapshot {
		return &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(70), "label-count": measurement.Int(1), "group-count": measurement.Int(1)}},
				{Name: "label", Data: map[string]measurement.Reading{"kubernetes.io/os": measurement.Str(os)}, Items: []measurement.ItemEntry{{
					Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
					Data: map[string]measurement.Reading{
						"node-count": measurement.Int(70), "node-list-ref": measurement.Str("kubernetes.io/os"),
						"truncated": measurement.Bool(true), "groups": measurement.Str("g-1"),
					},
				}}},
				{Name: "group", Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}, Data: map[string]measurement.Reading{"node-count": measurement.Int(70), "sample-nodes": measurement.Str(strings.Join(names[:5], ","))}}}},
			},
		}}}
	}

	full := "linux|" + strings.Join(names, ",")
	capped := "linux|" + strings.Join(names[:5], ",") + " (+65 more)"
	old, cur := dataOnly(full), withItems(capped)
	labelData := func(s *snapshotter.Snapshot) map[string]measurement.Reading {
		for _, st := range s.Measurements[0].Subtypes {
			if st.Name == "label" {
				return st.Data
			}
		}
		return nil
	}
	if res := Snapshots(old, cur); res.HasDrift() {
		t.Errorf("data-only upgrade with capped list reported drift: %v", paths(res))
	}
	// Diffing must not modify the snapshots it was given.
	if got := labelData(old)["kubernetes.io/os"].String(); got != full {
		t.Errorf("Snapshots mutated the baseline reading: got %q, want %q", got, full)
	}
	if got := labelData(cur)["kubernetes.io/os"].String(); got != capped {
		t.Errorf("Snapshots mutated the target reading: got %q, want %q", got, capped)
	}
	if res := Snapshots(cur, old); res.HasDrift() {
		t.Errorf("capped to data-only rollback reported drift: %v", paths(res))
	}
	if got := labelData(old)["kubernetes.io/os"].String(); got != full {
		t.Errorf("reverse Snapshots mutated the baseline reading: got %q, want %q", got, full)
	}
	if got := labelData(cur)["kubernetes.io/os"].String(); got != capped {
		t.Errorf("reverse Snapshots mutated the target reading: got %q, want %q", got, capped)
	}

	changedPrefix := append([]string{"a-renamed"}, names[1:5]...)
	if res := Snapshots(old, withItems("linux|"+strings.Join(changedPrefix, ",")+" (+65 more)")); !res.HasDrift() {
		t.Error("changed prefix name was not reported as drift")
	}
	if res := Snapshots(old, withItems("linux|"+strings.Join(names[:5], ",")+" (+64 more)")); !res.HasDrift() {
		t.Error("changed node total was not reported as drift")
	}
	if res := Snapshots(old, withItems("windows|"+strings.Join(names[:5], ",")+" (+65 more)")); !res.HasDrift() {
		t.Error("changed label value was not reported as drift")
	}
}

func TestSnapshots_DataOnlyCollapsedKeyKeepsLiteralFoldedEntry(t *testing.T) {
	t.Parallel()

	// Label "rack.zone" is collapsed on the new side. Label "rack" has two
	// values, so its "zone" reading folds onto the data key "rack.zone".
	collapsed := measurement.ItemEntry{
		Context: map[string]string{"key": "rack.zone"},
		Data: map[string]measurement.Reading{
			"collapsed": measurement.Bool(true), "node-count": measurement.Int(65),
			"distinct-values": measurement.Int(65), "min-nodes-per-value": measurement.Int(1),
			"max-nodes-per-value": measurement.Int(1),
		},
	}
	build := func(newRackZone string) (*snapshotter.Snapshot, *snapshotter.Snapshot) {
		oldData := map[string]string{"rack.zone": "zone|n1,n2", "rack.other": "other|n3"}
		for i := range 65 {
			v := fmt.Sprintf("v%02d", i)
			oldData["rack.zone."+v] = v + "|n1"
		}
		old := topologySnap(oldData, nil, false)
		old.Measurements[0].Subtypes[0].Data["node-count"] = measurement.Int(3)
		newSnap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(3), "label-count": measurement.Int(3), "group-count": measurement.Int(1)}},
				{Name: "label", Data: map[string]measurement.Reading{
					"rack.zone":  measurement.Str(newRackZone),
					"rack.other": measurement.Str("other|n3"),
				}, Items: []measurement.ItemEntry{collapsed}},
				{Name: "group", Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}, Data: map[string]measurement.Reading{"node-count": measurement.Int(3), "sample-nodes": measurement.Str("n1")}}}},
			},
		}}}
		return old, newSnap
	}

	old, same := build("zone|n1,n2")
	if res := Snapshots(old, same); res.HasDrift() {
		t.Errorf("unchanged literal folded entry reported drift: %v", paths(res))
	}
	old, changed := build("zone|n1")
	res := Snapshots(old, changed)
	if !res.HasDrift() {
		t.Fatalf("changed literal folded entry at the collapsed key name was hidden")
	}
	found := false
	for _, p := range paths(res) {
		if p == "NodeTopology.label.rack.zone" {
			found = true
		}
	}
	if !found {
		t.Errorf("drift paths = %v, want NodeTopology.label.rack.zone", paths(res))
	}
}

// twoGroupSnap builds a group-encoded snapshot with two groups whose sizes are
// a and b. Summary node-count stays a+b so only group-level counts differ.
func twoGroupSnap(a, b int, nodes string) *snapshotter.Snapshot {
	label := func(value, group string, n int) measurement.ItemEntry {
		return measurement.ItemEntry{
			Context: map[string]string{"key": "zone", "value": value},
			Data: map[string]measurement.Reading{
				"node-count": measurement.Int(n), "node-list": measurement.Str("gpu-01"),
				"truncated": measurement.Bool(true), "groups": measurement.Str(group),
			},
		}
	}
	group := func(id string, n int) measurement.ItemEntry {
		return measurement.ItemEntry{
			Context: map[string]string{"id": id},
			Data:    map[string]measurement.Reading{"node-count": measurement.Int(n), "sample-nodes": measurement.Str("gpu-01")},
		}
	}
	return &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
		Type: measurement.TypeNodeTopology,
		Subtypes: []measurement.Subtype{
			{Name: "summary", Data: map[string]measurement.Reading{
				"node-count": measurement.Int(a + b), "label-count": measurement.Int(2), "group-count": measurement.Int(2),
			}},
			{Name: "label", Data: map[string]measurement.Reading{
				"zone.us-west-2a": measurement.Str("us-west-2a|gpu-01"),
				"zone.us-west-2b": measurement.Str("us-west-2b|gpu-01"),
			}, Items: []measurement.ItemEntry{label("us-west-2a", "g-aaaaaaaaaaaa", a), label("us-west-2b", "g-bbbbbbbbbbbb", b)}},
			{Name: "group", Data: map[string]measurement.Reading{"nodes": measurement.Str(nodes)},
				Items: []measurement.ItemEntry{group("g-aaaaaaaaaaaa", a), group("g-bbbbbbbbbbbb", b)}},
		},
	}}}
}

func TestSnapshots_GroupDiffDetectsNodesMovingBetweenGroups(t *testing.T) {
	t.Parallel()

	before := twoGroupSnap(10, 10, "n1,n2")
	after := setInlineLabelNodeLists(twoGroupSnap(6, 14, "n1,n2"), "gpu-09")
	if res := Snapshots(before, after); !res.HasDrift() {
		t.Error("nodes moving between two existing groups were not reported as drift")
	}
	if res := Snapshots(before, setInlineLabelNodeLists(twoGroupSnap(10, 10, "n1,n3,n4"), "gpu-05")); res.HasDrift() {
		t.Errorf("changed group.data.nodes with unchanged group counts reported drift: %v", paths(res))
	}
}

// unevenCollapsedPair returns a pre-group snapshot whose collapsed-to-be
// hostname key has values carried by 1, 2 and 3 nodes, and the matching
// group-encoded snapshot.
func unevenCollapsedPair() (*snapshotter.Snapshot, *snapshotter.Snapshot) {
	counts := []int{1, 2, 3}
	oldData := map[string]measurement.Reading{"kubernetes.io/os": measurement.Str("linux|n1,n2,n3,n4,n5,n6")}
	oldItems := make([]measurement.ItemEntry, 0, 4)
	oldItems = append(oldItems, measurement.ItemEntry{
		Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
		Data: map[string]measurement.Reading{
			"node-count": measurement.Int(6), "node-list-ref": measurement.Str("kubernetes.io/os"), "truncated": measurement.Bool(false),
		},
	})
	node := 0
	for _, v := range []int{1, 0, 2} {
		c := counts[v]
		names := make([]string, 0, c)
		for range c {
			node++
			names = append(names, fmt.Sprintf("n%d", node))
		}
		key := fmt.Sprintf("kubernetes.io/hostname.h%d", v)
		oldData[key] = measurement.Str(fmt.Sprintf("h%d|%s", v, strings.Join(names, ",")))
		oldItems = append(oldItems, measurement.ItemEntry{
			Context: map[string]string{"key": "kubernetes.io/hostname", "value": fmt.Sprintf("h%d", v)},
			Data: map[string]measurement.Reading{
				"node-count": measurement.Int(c), "node-list-ref": measurement.Str(key), "truncated": measurement.Bool(false),
			},
		})
	}
	old := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
		Type: measurement.TypeNodeTopology,
		Subtypes: []measurement.Subtype{
			{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(6), "label-count": measurement.Int(len(oldItems))}},
			{Name: "label", Data: oldData, Items: oldItems},
		},
	}}}
	grouped := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
		Type: measurement.TypeNodeTopology,
		Subtypes: []measurement.Subtype{
			{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(6), "label-count": measurement.Int(2), "group-count": measurement.Int(1)}},
			{Name: "label", Data: map[string]measurement.Reading{"kubernetes.io/os": measurement.Str("linux|n1,n2,n3,n4,n5")}, Items: []measurement.ItemEntry{
				{
					Context: map[string]string{"key": "kubernetes.io/hostname"},
					Data: map[string]measurement.Reading{
						"collapsed": measurement.Bool(true), "node-count": measurement.Int(6),
						"distinct-values": measurement.Int(3), "min-nodes-per-value": measurement.Int(1),
						"max-nodes-per-value": measurement.Int(3),
					},
				},
				{
					Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
					Data: map[string]measurement.Reading{
						"node-count": measurement.Int(6), "node-list-ref": measurement.Str("kubernetes.io/os"),
						"truncated": measurement.Bool(true), "groups": measurement.Str("g-1"),
					},
				},
			}},
			{Name: "group", Data: map[string]measurement.Reading{"nodes": measurement.Str("n1,n2,n3,n4,n5,n6")},
				Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}, Data: map[string]measurement.Reading{
					"node-count": measurement.Int(6), "sample-nodes": measurement.Str("n1,n2,n3,n4,n5"),
				}}}},
		},
	}}}
	return old, grouped
}

func TestSnapshots_MixedGroupUnevenCollapsedCounts(t *testing.T) {
	t.Parallel()

	for _, viaJSON := range []bool{false, true} {
		old, grouped := unevenCollapsedPair()
		if viaJSON {
			raw, err := json.Marshal(old)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			old = &snapshotter.Snapshot{}
			if err := json.Unmarshal(raw, old); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			found := false
			for _, st := range old.Measurements[0].Subtypes {
				for _, it := range st.Items {
					if _, ok := it.Data["node-count"].Any().(float64); ok {
						found = true
					}
				}
			}
			if !found {
				t.Fatal("JSON round trip did not yield float64 node-count values")
			}
		}
		if res := Snapshots(old, grouped); res.HasDrift() {
			t.Errorf("viaJSON=%v: unchanged cluster across pre-group boundary reported drift: %v", viaJSON, paths(res))
		}
		if res := Snapshots(grouped, old); res.HasDrift() {
			t.Errorf("viaJSON=%v: reverse comparison reported drift: %v", viaJSON, paths(res))
		}
		// A changed per-value distribution must surface through min/max.
		for _, st := range grouped.Measurements[0].Subtypes {
			if st.Name == "label" {
				st.Items[0].Data["max-nodes-per-value"] = measurement.Int(4)
			}
		}
		if res := Snapshots(old, grouped); !res.HasDrift() {
			t.Errorf("viaJSON=%v: changed max-nodes-per-value was not reported as drift", viaJSON)
		}
	}
}

func TestSnapshots_DataOnlyCappedVersusCappedReportsDrift(t *testing.T) {
	t.Parallel()

	dataOnly := topologySnap(map[string]string{"kubernetes.io/os": "linux|a (+4 more)"}, nil, false)
	dataOnly.Measurements[0].Subtypes[0].Data["node-count"] = measurement.Int(5)
	current := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
		Type: measurement.TypeNodeTopology,
		Subtypes: []measurement.Subtype{
			{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(6), "label-count": measurement.Int(1), "group-count": measurement.Int(1)}},
			{Name: "label", Data: map[string]measurement.Reading{"kubernetes.io/os": measurement.Str("linux|a,b,c,d,e (+1 more)")}, Items: []measurement.ItemEntry{{
				Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
				Data: map[string]measurement.Reading{
					"node-count": measurement.Int(6), "node-list-ref": measurement.Str("kubernetes.io/os"),
					"truncated": measurement.Bool(true), "groups": measurement.Str("g-1"),
				},
			}}},
			{Name: "group", Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}, Data: map[string]measurement.Reading{"node-count": measurement.Int(6)}}}},
		},
	}}}
	wantLabelDrift := func(name string, res *Result) {
		for _, p := range paths(res) {
			if p == "NodeTopology.label.kubernetes.io/os" {
				return
			}
		}
		t.Errorf("%s: drift paths = %v, want NodeTopology.label.kubernetes.io/os", name, paths(res))
	}
	wantLabelDrift("data-only vs current", Snapshots(dataOnly, current))
	wantLabelDrift("current vs data-only", Snapshots(current, dataOnly))
}

func TestSnapshots_CollapsedKeyKeepsLiteralDottedDataKey(t *testing.T) {
	t.Parallel()

	collapsed := measurement.ItemEntry{
		Context: map[string]string{"key": "rack.zone"},
		Data: map[string]measurement.Reading{
			"collapsed": measurement.Bool(true), "node-count": measurement.Int(65),
			"distinct-values": measurement.Int(65), "min-nodes-per-value": measurement.Int(1),
			"max-nodes-per-value": measurement.Int(1),
		},
	}
	build := func(literal string) (*snapshotter.Snapshot, *snapshotter.Snapshot) {
		oldData := map[string]string{"rack.zone.x": "x|n1"}
		for i := range 65 {
			v := fmt.Sprintf("v%02d", i)
			oldData["rack.zone."+v] = v + "|n1"
		}
		old := topologySnap(oldData, nil, false)
		newSnap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(2), "label-count": measurement.Int(2), "group-count": measurement.Int(1)}},
				{Name: "label", Data: map[string]measurement.Reading{"rack.zone.x": measurement.Str(literal + "|n1")}, Items: []measurement.ItemEntry{
					collapsed,
					{Context: map[string]string{"key": "rack.zone.x", "value": literal}, Data: map[string]measurement.Reading{
						"node-count": measurement.Int(1), "node-list": measurement.Str("n1"), "truncated": measurement.Bool(false), "groups": measurement.Str("g-1"),
					}},
				}},
				{Name: "group", Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}}}},
			},
		}}}
		return old, newSnap
	}
	old, same := build("x")
	if res := Snapshots(old, same); res.HasDrift() {
		t.Errorf("unchanged literal rack.zone.x reported drift: %v", paths(res))
	}
	old, changed := build("y")
	if res := Snapshots(old, changed); !res.HasDrift() {
		t.Error("changed literal rack.zone.x was skipped while rack.zone was collapsed")
	}
}

// TestSnapshots_DataOnlySingleValuedKeyCollapsedOnTargetIsDrift compares a
// pre-items baseline where label "rack.zone" is single-valued (folded key
// "rack.zone") with a target where "rack.zone" has 65 distinct values and is
// collapsed. The baseline entry must not be skipped as collapsed data.
func TestSnapshots_DataOnlySingleValuedKeyCollapsedOnTargetIsDrift(t *testing.T) {
	t.Parallel()

	names := make([]string, 0, 65)
	for i := range 65 {
		names = append(names, fmt.Sprintf("n%02d", i))
	}
	old := topologySnap(map[string]string{"rack.zone": "true|" + strings.Join(names, ",")}, nil, false)
	old.Measurements[0].Subtypes[0].Data["node-count"] = measurement.Int(65)

	target := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
		Type: measurement.TypeNodeTopology,
		Subtypes: []measurement.Subtype{
			{Name: "summary", Data: map[string]measurement.Reading{"node-count": measurement.Int(65), "label-count": measurement.Int(1), "group-count": measurement.Int(65)}},
			{Name: "label", Data: map[string]measurement.Reading{}, Items: []measurement.ItemEntry{{
				Context: map[string]string{"key": "rack.zone"},
				Data: map[string]measurement.Reading{
					"collapsed": measurement.Bool(true), "node-count": measurement.Int(65),
					"distinct-values": measurement.Int(65), "min-nodes-per-value": measurement.Int(1),
					"max-nodes-per-value": measurement.Int(1),
				},
			}}},
			{Name: "group", Items: []measurement.ItemEntry{{Context: map[string]string{"id": "g-1"}, Data: map[string]measurement.Reading{"node-count": measurement.Int(65), "sample-nodes": measurement.Str("n00")}}}},
		},
	}}}

	for _, tc := range []struct {
		name         string
		base, target *snapshotter.Snapshot
	}{
		{"baseline to target", old, target},
		{"target to baseline", target, old},
	} {
		found := false
		for _, p := range paths(Snapshots(tc.base, tc.target)) {
			if p == "NodeTopology.label.rack.zone" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: drift paths = %v, want NodeTopology.label.rack.zone", tc.name, paths(Snapshots(tc.base, tc.target)))
		}
	}
}
