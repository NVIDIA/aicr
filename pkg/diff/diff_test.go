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

package diff

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/snapshotter"
)

func makeSnapshot(measurements ...*measurement.Measurement) *snapshotter.Snapshot {
	snap := snapshotter.NewSnapshot()
	snap.Header = header.Header{
		Kind:       header.KindSnapshot,
		APIVersion: header.GroupVersionV1,
		Metadata:   map[string]string{},
	}
	snap.Measurements = measurements
	return snap
}

func makeMeasurement(t measurement.Type, subtypes ...measurement.Subtype) *measurement.Measurement {
	return &measurement.Measurement{
		Type:     t,
		Subtypes: subtypes,
	}
}

func makeSubtype(name string, data map[string]measurement.Reading) measurement.Subtype {
	return measurement.Subtype{
		Name: name,
		Data: data,
	}
}

func makePFSubtype(
	data map[string]measurement.Reading,
	contextValues map[string]string,
	items []measurement.ItemEntry,
) measurement.Subtype {

	return measurement.Subtype{
		Name:    "PF",
		Data:    data,
		Context: contextValues,
		Items:   items,
	}
}

func paths(result *Result) []string {
	got := make([]string, len(result.Changes))
	for i := range result.Changes {
		got[i] = result.Changes[i].Path
	}
	return got
}

func assertChanges(t *testing.T, result *Result, want []Change) {
	t.Helper()
	if !reflect.DeepEqual(result.Changes, want) {
		t.Fatalf("changes = %#v, want %#v", result.Changes, want)
	}
}

func TestSnapshots_ExcludeWorkloadImageObservations(t *testing.T) {
	k8s := func(pod, uid, legacyVersion string) *measurement.Measurement {
		return makeMeasurement(measurement.TypeK8s,
			measurement.Subtype{
				Name: "workload-images",
				Data: map[string]measurement.Reading{"coverage": measurement.Str("complete")},
				Items: []measurement.ItemEntry{{
					Context: map[string]string{"pod": pod, "pod-uid": uid},
					Data:    map[string]measurement.Reading{"requested-image": measurement.Str("worker:stable")},
				}},
			},
			makeSubtype("image", map[string]measurement.Reading{"worker": measurement.Str(legacyVersion)}),
		)
	}

	baseline := makeSnapshot(k8s("aicr-agent-first", "uid-first", "stable"))
	replacement := makeSnapshot(k8s("aicr-agent-second", "uid-second", "stable"))
	updatedLegacy := makeSnapshot(k8s("aicr-agent-second", "uid-second", "next"))
	empty := makeSnapshot()
	for _, tc := range []struct {
		name             string
		baseline, target *snapshotter.Snapshot
		wantPaths        []string
	}{
		{"Pod churn", baseline, replacement, []string{}},
		{"legacy image change", baseline, updatedLegacy, []string{"K8s.image.worker"}},
		{"added K8s", empty, replacement, []string{"K8s.image.worker"}},
		{"removed K8s", baseline, empty, []string{"K8s.image.worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := paths(Snapshots(tc.baseline, tc.target)); !reflect.DeepEqual(got, tc.wantPaths) {
				t.Fatalf("changed paths = %v, want %v", got, tc.wantPaths)
			}
		})
	}
}

func TestSnapshots_SubtypeContext(t *testing.T) {
	tests := []struct {
		name       string
		baseline   map[string]string
		target     map[string]string
		wantKind   ChangeKind
		wantBase   *string
		wantTarget *string
	}{
		{"added", nil, map[string]string{"node": "n1"}, Added, nil, strPtr("n1")},
		{"removed", map[string]string{"node": "n1"}, nil, Removed, strPtr("n1"), nil},
		{"modified", map[string]string{"node": "n1"}, map[string]string{"node": "n2"}, Modified, strPtr("n1"), strPtr("n2")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
				makePFSubtype(nil, tt.baseline, nil),
			))
			target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
				makePFSubtype(nil, tt.target, nil),
			))

			assertChanges(t, Snapshots(baseline, target), []Change{{
				Kind:     tt.wantKind,
				Severity: SeverityInfo,
				Path:     "Network.PF.context.node",
				Baseline: tt.wantBase,
				Target:   tt.wantTarget,
			}})
		})
	}
}

func TestSnapshots_AddedRemovedSubtypeWithOnlyContext(t *testing.T) {
	contextOnly := makePFSubtype(nil, map[string]string{"node": "n1"}, nil)
	emptyMeasurement := makeMeasurement(measurement.Type("Network"))
	structuredMeasurement := makeMeasurement(measurement.Type("Network"), contextOnly)

	tests := []struct {
		name     string
		baseline *snapshotter.Snapshot
		target   *snapshotter.Snapshot
		want     Change
	}{
		{
			name:     "added",
			baseline: makeSnapshot(emptyMeasurement),
			target:   makeSnapshot(structuredMeasurement),
			want: Change{
				Kind: Added, Severity: SeverityInfo, Path: "Network.PF.context.node", Target: strPtr("n1"),
			},
		},
		{
			name:     "removed",
			baseline: makeSnapshot(structuredMeasurement),
			target:   makeSnapshot(emptyMeasurement),
			want: Change{
				Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.context.node", Baseline: strPtr("n1"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, Snapshots(tt.baseline, tt.target), []Change{tt.want})
		})
	}
}

func TestSnapshots_AddedRemovedMeasurementWithOnlyContext(t *testing.T) {
	structured := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, map[string]string{"node": "n1"}, nil),
	))
	empty := makeSnapshot()

	tests := []struct {
		name     string
		baseline *snapshotter.Snapshot
		target   *snapshotter.Snapshot
		want     Change
	}{
		{
			name:     "added",
			baseline: empty,
			target:   structured,
			want: Change{
				Kind: Added, Severity: SeverityInfo, Path: "Network.PF.context.node", Target: strPtr("n1"),
			},
		},
		{
			name:     "removed",
			baseline: structured,
			target:   empty,
			want: Change{
				Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.context.node", Baseline: strPtr("n1"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, Snapshots(tt.baseline, tt.target), []Change{tt.want})
		})
	}
}

func TestSnapshots_SubtypeItems(t *testing.T) {
	baselineItems := []measurement.ItemEntry{{
		Context: map[string]string{"name": "pf0"},
		Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
	}}
	targetItems := []measurement.ItemEntry{
		{
			Context: map[string]string{"name": "pf1"},
			Data:    map[string]measurement.Reading{"mtu": measurement.Int(9000)},
		},
		{
			Context: map[string]string{"name": "pf2"},
			Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
		},
	}

	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, baselineItems),
	))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, targetItems),
	))
	result := Snapshots(baseline, target)

	wantPaths := []string{
		"Network.PF.items.length",
		"Network.PF.items[0].context.name",
		"Network.PF.items[0].data.mtu",
		"Network.PF.items[1].context.name",
		"Network.PF.items[1].data.mtu",
	}
	if got := paths(result); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("paths = %v, want %v", got, wantPaths)
	}
	assertChanges(t, result, []Change{
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("1"), Target: strPtr("2")},
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Baseline: strPtr("pf0"), Target: strPtr("pf1")},
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Baseline: strPtr("1500"), Target: strPtr("9000")},
		{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[1].context.name", Target: strPtr("pf2")},
		{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[1].data.mtu", Target: strPtr("1500")},
	})
}

func TestSnapshots_EmptyItemAdditionDetected(t *testing.T) {
	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, nil),
	))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, []measurement.ItemEntry{{}}),
	))

	assertChanges(t, Snapshots(baseline, target), []Change{{
		Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("0"), Target: strPtr("1"),
	}})
}

func TestSnapshots_ItemRemoval(t *testing.T) {
	baselineItems := []measurement.ItemEntry{
		{
			Context: map[string]string{"name": "pf0"},
			Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
		},
		{
			Context: map[string]string{"name": "pf1"},
			Data:    map[string]measurement.Reading{"mtu": measurement.Int(9000)},
		},
	}
	targetItems := baselineItems[:1]

	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, baselineItems),
	))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, targetItems),
	))

	assertChanges(t, Snapshots(baseline, target), []Change{
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("2"), Target: strPtr("1")},
		{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[1].context.name", Baseline: strPtr("pf1")},
		{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[1].data.mtu", Baseline: strPtr("9000")},
	})
}

func TestSnapshots_ItemReorderIsDrift(t *testing.T) {
	pf0 := measurement.ItemEntry{
		Context: map[string]string{"name": "pf0"},
		Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
	}
	pf1 := measurement.ItemEntry{
		Context: map[string]string{"name": "pf1"},
		Data:    map[string]measurement.Reading{"mtu": measurement.Int(9000)},
	}
	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, []measurement.ItemEntry{pf0, pf1}),
	))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, []measurement.ItemEntry{pf1, pf0}),
	))

	assertChanges(t, Snapshots(baseline, target), []Change{
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Baseline: strPtr("pf0"), Target: strPtr("pf1")},
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Baseline: strPtr("1500"), Target: strPtr("9000")},
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[1].context.name", Baseline: strPtr("pf1"), Target: strPtr("pf0")},
		{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[1].data.mtu", Baseline: strPtr("9000"), Target: strPtr("1500")},
	})
}

func TestSnapshots_ItemNilReading(t *testing.T) {
	var typedNil *measurement.Scalar[int]
	tests := []struct {
		name       string
		baseline   measurement.Reading
		target     measurement.Reading
		wantBase   string
		wantTarget string
	}{
		{"literal nil baseline", nil, measurement.Int(1500), "<nil>", "1500"},
		{"typed nil baseline", typedNil, measurement.Int(1500), "<nil>", "1500"},
		{"typed nil target", measurement.Int(1500), typedNil, "1500", "<nil>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
				makePFSubtype(nil, nil, []measurement.ItemEntry{{
					Data: map[string]measurement.Reading{"mtu": tt.baseline},
				}}),
			))
			target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
				makePFSubtype(nil, nil, []measurement.ItemEntry{{
					Data: map[string]measurement.Reading{"mtu": tt.target},
				}}),
			))

			assertChanges(t, Snapshots(baseline, target), []Change{{
				Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Baseline: strPtr(tt.wantBase), Target: strPtr(tt.wantTarget),
			}})
		})
	}
}

func TestSnapshots_AddedRemovedSubtypeWithOnlyItems(t *testing.T) {
	items := []measurement.ItemEntry{{
		Context: map[string]string{"name": "pf0"},
		Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
	}}
	emptyMeasurement := makeMeasurement(measurement.Type("Network"))
	structuredMeasurement := makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, items),
	)

	tests := []struct {
		name     string
		baseline *snapshotter.Snapshot
		target   *snapshotter.Snapshot
		want     []Change
	}{
		{
			name:     "added",
			baseline: makeSnapshot(emptyMeasurement),
			target:   makeSnapshot(structuredMeasurement),
			want: []Change{
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items.length", Target: strPtr("1")},
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Target: strPtr("pf0")},
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Target: strPtr("1500")},
			},
		},
		{
			name:     "removed",
			baseline: makeSnapshot(structuredMeasurement),
			target:   makeSnapshot(emptyMeasurement),
			want: []Change{
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("1")},
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Baseline: strPtr("pf0")},
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Baseline: strPtr("1500")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, Snapshots(tt.baseline, tt.target), tt.want)
		})
	}
}

func TestSnapshots_AddedRemovedMeasurementWithOnlyItems(t *testing.T) {
	structured := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(nil, nil, []measurement.ItemEntry{{
			Context: map[string]string{"name": "pf0"},
			Data:    map[string]measurement.Reading{"mtu": measurement.Int(1500)},
		}}),
	))
	empty := makeSnapshot()

	tests := []struct {
		name     string
		baseline *snapshotter.Snapshot
		target   *snapshotter.Snapshot
		want     []Change
	}{
		{
			name:     "added",
			baseline: empty,
			target:   structured,
			want: []Change{
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items.length", Target: strPtr("1")},
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Target: strPtr("pf0")},
				{Kind: Added, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Target: strPtr("1500")},
			},
		},
		{
			name:     "removed",
			baseline: structured,
			target:   empty,
			want: []Change{
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("1")},
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[0].context.name", Baseline: strPtr("pf0")},
				{Kind: Removed, Severity: SeverityInfo, Path: "Network.PF.items[0].data.mtu", Baseline: strPtr("1500")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertChanges(t, Snapshots(tt.baseline, tt.target), tt.want)
		})
	}
}

func TestSnapshots_StructuredFieldsDeterministic(t *testing.T) {
	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(
			map[string]measurement.Reading{
				"zeta":  measurement.Str("before-z"),
				"alpha": measurement.Str("before-a"),
			},
			map[string]string{
				"zone": "west",
				"node": "n1",
			},
			[]measurement.ItemEntry{{
				Context: map[string]string{"zone": "west", "name": "pf0"},
				Data: map[string]measurement.Reading{
					"speed": measurement.Int(100),
					"mtu":   measurement.Int(1500),
				},
			}},
		),
	))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"),
		makePFSubtype(
			map[string]measurement.Reading{
				"zeta":  measurement.Str("after-z"),
				"alpha": measurement.Str("after-a"),
			},
			map[string]string{
				"zone": "east",
				"node": "n2",
			},
			[]measurement.ItemEntry{{
				Context: map[string]string{"zone": "east", "name": "pf1"},
				Data: map[string]measurement.Reading{
					"speed": measurement.Int(200),
					"mtu":   measurement.Int(9000),
				},
			}},
		),
	))

	first := Snapshots(baseline, target)
	if len(first.Changes) == 0 {
		t.Fatal("expected structured field changes")
	}
	for i := range 100 {
		next := Snapshots(baseline, target)
		if !reflect.DeepEqual(first.Changes, next.Changes) {
			t.Fatalf("run %d changes = %#v, want %#v", i, next.Changes, first.Changes)
		}
	}
}

func TestSnapshots_ReservedDataKeysUseDistinctDeterministicPaths(t *testing.T) {
	tests := []struct {
		name     string
		baseline measurement.Subtype
		target   measurement.Subtype
		want     []Change
	}{
		{
			name: "subtype context namespace",
			baseline: makePFSubtype(
				map[string]measurement.Reading{"context.node": measurement.Str("before")},
				map[string]string{"node": "n1"},
				nil,
			),
			target: makePFSubtype(
				map[string]measurement.Reading{"context.node": measurement.Str("after")},
				map[string]string{"node": "n2"},
				nil,
			),
			want: []Change{
				{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.context.node", Baseline: strPtr("n1"), Target: strPtr("n2")},
				{Kind: Modified, Severity: SeverityInfo, Path: `Network.PF["context.node"]`, Baseline: strPtr("before"), Target: strPtr("after")},
			},
		},
		{
			name: "subtype items namespace",
			baseline: makePFSubtype(
				map[string]measurement.Reading{"items.length": measurement.Str("before")},
				nil,
				nil,
			),
			target: makePFSubtype(
				map[string]measurement.Reading{"items.length": measurement.Str("after")},
				nil,
				[]measurement.ItemEntry{{}},
			),
			want: []Change{
				{Kind: Modified, Severity: SeverityInfo, Path: "Network.PF.items.length", Baseline: strPtr("0"), Target: strPtr("1")},
				{Kind: Modified, Severity: SeverityInfo, Path: `Network.PF["items.length"]`, Baseline: strPtr("before"), Target: strPtr("after")},
			},
		},
		{
			name: "item data uses the same encoding",
			baseline: makePFSubtype(nil, nil, []measurement.ItemEntry{{
				Data: map[string]measurement.Reading{"context.node": measurement.Str("before")},
			}}),
			target: makePFSubtype(nil, nil, []measurement.ItemEntry{{
				Data: map[string]measurement.Reading{"context.node": measurement.Str("after")},
			}}),
			want: []Change{{
				Kind: Modified, Severity: SeverityInfo, Path: `Network.PF.items[0].data["context.node"]`, Baseline: strPtr("before"), Target: strPtr("after"),
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"), tt.baseline))
			target := makeSnapshot(makeMeasurement(measurement.Type("Network"), tt.target))

			first := Snapshots(baseline, target)
			assertChanges(t, first, tt.want)
			for i := range 100 {
				next := Snapshots(baseline, target)
				if !reflect.DeepEqual(first.Changes, next.Changes) {
					t.Fatalf("run %d changes = %#v, want %#v", i, next.Changes, first.Changes)
				}
			}
		})
	}
}

func TestSnapshots_IdenticalSnapshots(t *testing.T) {
	snap := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version":  measurement.Str("1.32.4"),
				"platform": measurement.Str("eks"),
			}),
		),
	)

	result := Snapshots(snap, snap)

	if result.HasDrift() {
		t.Errorf("expected no drift for identical snapshots, got %d changes", result.Summary.Total)
	}
}

func TestSnapshots_ModifiedReading(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.31.0"),
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
			}),
		),
	)

	result := Snapshots(baseline, target)

	if result.Summary.Modified != 1 {
		t.Fatalf("expected 1 modified, got %d", result.Summary.Modified)
	}

	c := result.Changes[0]
	if c.Kind != Modified || c.Severity != SeverityInfo {
		t.Errorf("expected Modified/info, got %s/%s", c.Kind, c.Severity)
	}
	if c.Path != "K8s.server.version" {
		t.Errorf("expected path K8s.server.version, got %s", c.Path)
	}
	if c.Baseline == nil || c.Target == nil {
		t.Fatalf("expected non-nil Baseline and Target, got %v / %v", c.Baseline, c.Target)
	}
	if *c.Baseline != "1.31.0" || *c.Target != "1.32.4" {
		t.Errorf("expected 1.31.0 → 1.32.4, got %s → %s", *c.Baseline, *c.Target)
	}
}

func TestSnapshots_AddedReading(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeGPU,
			makeSubtype("device", map[string]measurement.Reading{
				"driver": measurement.Str("535.129.03"),
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeGPU,
			makeSubtype("device", map[string]measurement.Reading{
				"driver": measurement.Str("535.129.03"),
				"model":  measurement.Str("H100"),
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Added != 1 {
		t.Fatalf("expected 1 added, got %d", result.Summary.Added)
	}
}

func TestSnapshots_RemovedReading(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeOS,
			makeSubtype("release", map[string]measurement.Reading{
				"ID":      measurement.Str("ubuntu"),
				"VERSION": measurement.Str("24.04"),
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeOS,
			makeSubtype("release", map[string]measurement.Reading{
				"ID": measurement.Str("ubuntu"),
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Removed != 1 {
		t.Fatalf("expected 1 removed, got %d", result.Summary.Removed)
	}
}

func TestSnapshots_MixedChanges(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version":  measurement.Str("1.31.0"),
				"platform": measurement.Str("eks"),
			}),
		),
		makeMeasurement(measurement.TypeSystemD,
			makeSubtype("kubelet", map[string]measurement.Reading{
				"active": measurement.Str("active"),
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
			}),
		),
		makeMeasurement(measurement.TypeGPU,
			makeSubtype("device", map[string]measurement.Reading{
				"driver": measurement.Str("535.129.03"),
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Modified != 1 {
		t.Errorf("expected 1 modified, got %d", result.Summary.Modified)
	}
	if result.Summary.Removed != 2 {
		t.Errorf("expected 2 removed, got %d", result.Summary.Removed)
	}
	if result.Summary.Added != 1 {
		t.Errorf("expected 1 added, got %d", result.Summary.Added)
	}
}

func TestSnapshots_EmptySnapshots(t *testing.T) {
	result := Snapshots(makeSnapshot(), makeSnapshot())
	if result.HasDrift() {
		t.Errorf("expected no drift for empty snapshots")
	}
}

func TestSnapshotsWithContext_MidTraversalCancellation(t *testing.T) {
	baselineData := make(map[string]measurement.Reading, 64)
	targetData := make(map[string]measurement.Reading, 64)
	for i := range 64 {
		key := fmt.Sprintf("reading-%02d", i)
		baselineData[key] = measurement.Int(i)
		targetData[key] = measurement.Int(i + 1)
	}
	baseline := makeSnapshot(makeMeasurement(measurement.TypeK8s, makeSubtype("server", baselineData)))
	target := makeSnapshot(makeMeasurement(measurement.TypeK8s, makeSubtype("server", targetData)))
	probeCtx := &countingContext{Context: t.Context()}
	probeResult, err := SnapshotsWithContext(probeCtx, baseline, target)
	if err != nil {
		t.Fatalf("SnapshotsWithContext() probe error = %v", err)
	}
	// The final summary traversal checks the context once per accumulated
	// change. Cancel halfway through it without depending on the number of
	// checkpoints used by earlier comparison stages.
	cancelAt := probeCtx.checks - probeResult.Summary.Total/2
	if cancelAt <= 0 || cancelAt >= probeCtx.checks {
		t.Fatalf("derived cancellation checkpoint = %d, probe checks = %d", cancelAt, probeCtx.checks)
	}

	tests := []struct {
		name     string
		cause    error
		wantCode aicrerrors.ErrorCode
	}{
		{name: "canceled", cause: context.Canceled, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "deadline", cause: context.DeadlineExceeded, wantCode: aicrerrors.ErrCodeTimeout},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newCheckpointContext(t.Context(), cancelAt, tt.cause)
			result, err := SnapshotsWithContext(ctx, baseline, target)
			if result != nil {
				t.Fatalf("SnapshotsWithContext() result = %#v, want nil after cancellation", result)
			}
			if errorstest.ReportedCode(err) != tt.wantCode {
				t.Errorf("SnapshotsWithContext() error = %v, want code %s", err, tt.wantCode)
			}
			if !stderrors.Is(err, tt.cause) {
				t.Errorf("SnapshotsWithContext() error = %v, want cause %v", err, tt.cause)
			}
			if ctx.checks < cancelAt {
				t.Errorf("context checks = %d, want at least %d to prove traversal began", ctx.checks, cancelAt)
			}
		})
	}
}

func TestSnapshotsWithContext_LegacyOutputUnchanged(t *testing.T) {
	baseline := makeSnapshot(makeMeasurement(measurement.Type("Network"), makePFSubtype(
		map[string]measurement.Reading{"mtu": measurement.Int(1500)},
		map[string]string{"node": "n1"},
		[]measurement.ItemEntry{{
			Context: map[string]string{"name": "pf0"},
			Data:    map[string]measurement.Reading{"speed": measurement.Int(100)},
		}},
	)))
	target := makeSnapshot(makeMeasurement(measurement.Type("Network"), makePFSubtype(
		map[string]measurement.Reading{"mtu": measurement.Int(9000)},
		map[string]string{"node": "n2"},
		[]measurement.ItemEntry{{
			Context: map[string]string{"name": "pf1"},
			Data:    map[string]measurement.Reading{"speed": measurement.Int(200)},
		}},
	)))

	legacy := Snapshots(baseline, target)
	withContext, err := SnapshotsWithContext(t.Context(), baseline, target)
	if err != nil {
		t.Fatalf("SnapshotsWithContext() error = %v", err)
	}
	if !reflect.DeepEqual(withContext, legacy) {
		t.Errorf("SnapshotsWithContext() = %#v, want legacy output %#v", withContext, legacy)
	}
}

type checkpointContext struct {
	context.Context
	cancelAt int
	cause    error
	done     chan struct{}
	checks   int
	closed   bool
}

type countingContext struct {
	context.Context
	checks int
}

func (c *countingContext) Err() error {
	c.checks++
	return c.Context.Err()
}

func newCheckpointContext(parent context.Context, cancelAt int, cause error) *checkpointContext {
	return &checkpointContext{
		Context:  parent,
		cancelAt: cancelAt,
		cause:    cause,
		done:     make(chan struct{}),
	}
}

func (c *checkpointContext) Done() <-chan struct{} {
	return c.done
}

func (c *checkpointContext) Err() error {
	c.checks++
	if c.checks < c.cancelAt {
		return nil
	}
	if !c.closed {
		close(c.done)
		c.closed = true
	}
	return c.cause
}

// TestHasDrift_DerivedFromChanges verifies HasDrift derives from len(Changes)
// rather than Summary.Total, so a caller-constructed Result whose Summary
// hasn't been populated still reports drift correctly. Also verifies a nil
// receiver returns false instead of panicking.
func TestHasDrift_DerivedFromChanges(t *testing.T) {
	tests := []struct {
		name   string
		result *Result
		want   bool
	}{
		{"nil receiver", nil, false},
		{"empty changes, zero summary", &Result{Changes: []Change{}}, false},
		{
			name: "changes present but summary zero (caller-constructed)",
			result: &Result{
				Changes: []Change{
					{Kind: Modified, Severity: SeverityInfo, Path: "K8s.server.version", Baseline: strPtr("a"), Target: strPtr("b")},
				},
				// Summary.Total intentionally left at 0
			},
			want: true,
		},
		{
			name: "summary populated, no changes (mismatched but Changes wins)",
			result: &Result{
				Changes: []Change{},
				Summary: Summary{Total: 99},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.result.HasDrift(); got != tt.want {
				t.Errorf("HasDrift() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSnapshots_NilInputs(t *testing.T) {
	result := Snapshots(nil, nil)
	if result.HasDrift() {
		t.Errorf("expected no drift for nil snapshots")
	}
	if result.Changes == nil {
		t.Errorf("expected non-nil changes slice")
	}
}

func TestSnapshots_NilMeasurementEntries(t *testing.T) {
	// Snapshots loaded from malformed YAML may contain nil entries.
	// Should skip them without panicking.
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
		nil, // malformed entry
	)
	target := makeSnapshot(
		nil,
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
	)

	result := Snapshots(baseline, target)
	if result.HasDrift() {
		t.Errorf("expected no drift — nil entries should be skipped, got %d changes", result.Summary.Total)
	}
}

func TestSnapshots_NilReadingValues(t *testing.T) {
	// A malformed snapshot can have nil Reading values in the Data map.
	// safeReadingString must handle them without panicking.
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
				"nilkey":  nil,
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.33.0"),
				"nilkey":  nil,
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Modified != 1 {
		t.Errorf("expected 1 modified change, got %d", result.Summary.Modified)
	}
}

func TestSnapshots_NilVsNonNilReading(t *testing.T) {
	// When one side has nil and the other has a concrete Reading,
	// the diff must surface a change (not silently skip it).
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
				"missing": nil,
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
				"missing": measurement.Str("now-present"),
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Modified != 1 {
		t.Errorf("expected 1 modified change (nil→value), got %d", result.Summary.Modified)
	}
	for _, c := range result.Changes {
		if c.Path == "K8s.server.missing" {
			if c.Baseline == nil || *c.Baseline != "<nil>" {
				t.Errorf("baseline for nil reading = %v, want pointer to %q", c.Baseline, "<nil>")
			}
			if c.Target == nil || *c.Target != "now-present" {
				t.Errorf("target = %v, want pointer to %q", c.Target, "now-present")
			}
		}
	}
}

// TestSnapshots_ExplicitEmptyStringPreserved verifies the *string schema fix:
// a Modified change from "X" to Str("") must serialize/preserve the empty
// string distinctly from a Removed change. omitempty on a plain string would
// drop the "" target, making the two indistinguishable downstream.
func TestSnapshots_ExplicitEmptyStringPreserved(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str("1.32.4"),
			}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{
				"version": measurement.Str(""),
			}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Modified != 1 {
		t.Fatalf("expected 1 modified change, got %d", result.Summary.Modified)
	}

	c := result.Changes[0]
	if c.Kind != Modified {
		t.Errorf("expected Modified, got %s", c.Kind)
	}
	if c.Target == nil {
		t.Fatal("expected non-nil Target pointer for explicit empty-string reading")
	}
	if *c.Target != "" {
		t.Errorf("expected Target to be explicit empty string, got %q", *c.Target)
	}
	if c.Baseline == nil || *c.Baseline != "1.32.4" {
		t.Errorf("expected Baseline pointer to %q, got %v", "1.32.4", c.Baseline)
	}
}

func TestSnapshots_DeterministicOrder(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeOS,
			makeSubtype("release", map[string]measurement.Reading{"ID": measurement.Str("ubuntu")}),
		),
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.31.0")}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeOS,
			makeSubtype("release", map[string]measurement.Reading{"ID": measurement.Str("rhel")}),
		),
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
	)

	for i := range 10 {
		result := Snapshots(baseline, target)
		if len(result.Changes) != 2 {
			t.Fatalf("run %d: expected 2 changes, got %d", i, len(result.Changes))
		}
		if result.Changes[0].Path != "K8s.server.version" {
			t.Errorf("run %d: expected K8s.server.version first, got %s", i, result.Changes[0].Path)
		}
	}
}

func TestSnapshots_AddedMeasurementType(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
		makeMeasurement(measurement.TypeGPU,
			makeSubtype("device", map[string]measurement.Reading{"driver": measurement.Str("535.129.03")}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Added != 1 {
		t.Errorf("expected 1 added (new measurement type), got %d", result.Summary.Added)
	}
}

func TestSnapshots_RemovedMeasurementType(t *testing.T) {
	baseline := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
		makeMeasurement(measurement.TypeGPU,
			makeSubtype("device", map[string]measurement.Reading{"driver": measurement.Str("535.129.03")}),
		),
	)
	target := makeSnapshot(
		makeMeasurement(measurement.TypeK8s,
			makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.32.4")}),
		),
	)

	result := Snapshots(baseline, target)
	if result.Summary.Removed != 1 {
		t.Errorf("expected 1 removed (dropped measurement type), got %d", result.Summary.Removed)
	}
}

func TestSnapshots_SourceSetByCaller(t *testing.T) {
	// Snapshots() does not populate BaselineSource/TargetSource from metadata.
	// The caller (CLI) sets these after the call to provide the file path or URI.
	result := Snapshots(makeSnapshot(), makeSnapshot())
	if result.BaselineSource != "" {
		t.Errorf("expected empty baseline source, got %q", result.BaselineSource)
	}
	if result.TargetSource != "" {
		t.Errorf("expected empty target source, got %q", result.TargetSource)
	}

	result.BaselineSource = "before.yaml"
	result.TargetSource = "after.yaml"
	if result.BaselineSource != "before.yaml" {
		t.Errorf("expected baseline source before.yaml, got %q", result.BaselineSource)
	}
}

// --- Table Output Tests ---

func TestWriteTable_WithChanges(t *testing.T) {
	result := &Result{
		Changes: []Change{
			{Kind: Modified, Severity: SeverityInfo, Path: "K8s.server.version", Baseline: strPtr("1.31.0"), Target: strPtr("1.32.4")},
			{Kind: Added, Severity: SeverityInfo, Path: "GPU.device.memory", Target: strPtr("81559 MiB")},
		},
		Summary: Summary{Added: 1, Modified: 1, Total: 2},
	}

	var buf bytes.Buffer
	if err := WriteTable(&buf, result); err != nil {
		t.Fatalf("WriteTable failed: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "CHANGES") {
		t.Errorf("expected CHANGES header in table output")
	}
	if !strings.Contains(output, "K8s.server.version") {
		t.Errorf("expected path in table output")
	}
	if !strings.Contains(output, "MODIFIED") {
		t.Errorf("expected MODIFIED kind in table output")
	}
}

// TestWriteTable_NilResult verifies that WriteTable refuses to render a nil
// Result instead of panicking on the len(result.Changes) deref.
func TestWriteTable_NilResult(t *testing.T) {
	var buf bytes.Buffer
	err := WriteTable(&buf, nil)
	if err == nil {
		t.Fatal("expected error for nil Result, got nil")
	}
	if !strings.Contains(err.Error(), "non-nil Result") {
		t.Errorf("expected error mentioning non-nil Result, got: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no output for nil Result, got %d bytes", buf.Len())
	}
}

func TestWriteTable_NoChanges(t *testing.T) {
	result := &Result{
		Changes: []Change{},
		Summary: Summary{},
	}

	var buf bytes.Buffer
	if err := WriteTable(&buf, result); err != nil {
		t.Fatalf("WriteTable failed: %v", err)
	}

	if !strings.Contains(buf.String(), "NO CHANGES") {
		t.Errorf("expected NO CHANGES for empty diff")
	}
}

func TestWriteTable_DriftDetected(t *testing.T) {
	result := &Result{
		Changes: []Change{
			{Kind: Modified, Severity: SeverityInfo, Path: "K8s.server.version", Baseline: strPtr("1.31.0"), Target: strPtr("1.32.4")},
		},
		Summary: Summary{Modified: 1, Total: 1},
	}

	var buf bytes.Buffer
	if err := WriteTable(&buf, result); err != nil {
		t.Fatalf("WriteTable failed: %v", err)
	}

	if !strings.Contains(buf.String(), "DRIFT DETECTED") {
		t.Errorf("expected DRIFT DETECTED footer")
	}
}

// TestWriteTable_ControlCharactersStayInCell pins that a value or path holding
// a table-breaking control character or ESC renders escaped inside its own cell.
func TestWriteTable_ControlCharactersStayInCell(t *testing.T) {
	tests := []struct {
		name   string
		change Change
		want   []string
	}{
		{
			name: "tab-separated sysctl value",
			change: Change{Kind: Modified, Severity: SeverityInfo, Path: "OS.sysctl./proc/sys/fs/file-nr",
				Baseline: strPtr("2656\t0\t9223372036854775807"), Target: strPtr("2912\t0\t9223372036854775807")},
			want: []string{"MODIFIED", "OS.sysctl./proc/sys/fs/file-nr", `"2656\t0\t9223372036854775807"`, `"2912\t0\t9223372036854775807"`},
		},
		{
			name: "multi-line value",
			change: Change{Kind: Added, Severity: SeverityInfo, Path: "OS.kmod.params",
				Target: strPtr("line1\nMODIFIED  K8s.server.version  v1.30  v1.31\r")},
			want: []string{"ADDED", "OS.kmod.params", "-", `"line1\nMODIFIED  K8s.server.version  v1.30  v1.31\r"`},
		},
		{
			name: "path with a tab",
			change: Change{Kind: Removed, Severity: SeverityInfo, Path: "OS.sysctl.a\tb",
				Baseline: strPtr("1")},
			want: []string{"REMOVED", `"OS.sysctl.a\tb"`, "1", "-"},
		},
		{
			name: "vertical tab and form feed",
			change: Change{Kind: Modified, Severity: SeverityInfo, Path: "OS.kmod.params",
				Baseline: strPtr("a\vb"), Target: strPtr("c\fd")},
			want: []string{"MODIFIED", "OS.kmod.params", `"a\vb"`, `"c\fd"`},
		},
		{
			name: "terminal escape sequence",
			change: Change{Kind: Added, Severity: SeverityInfo, Path: "OS.kmod.params",
				Target: strPtr("\x1b[31mred\x1b[0m")},
			want: []string{"ADDED", "OS.kmod.params", "-", `"\x1b[31mred\x1b[0m"`},
		},
		{
			name: "other control and format characters",
			change: Change{Kind: Modified, Severity: SeverityInfo, Path: "OS.kmod.a\u202eb",
				Baseline: strPtr("a\bb"), Target: strPtr("c\u009b2Jd")},
			want: []string{"MODIFIED", `OS.kmod.a\u202eb`, `a\x08b`, `c\x9b2Jd`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &Result{Changes: []Change{tt.change}}
			var buf bytes.Buffer
			if err := WriteTable(&buf, result); err != nil {
				t.Fatalf("WriteTable failed: %v", err)
			}

			// CHANGES line, header, separator, one row, blank line, footer.
			lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
			if len(lines) != 6 {
				t.Fatalf("got %d lines, want 6:\n%s", len(lines), buf.String())
			}
			row := lines[3]
			for _, cell := range tt.want {
				if !strings.Contains(row, cell) {
					t.Errorf("row %q does not contain cell %q", row, cell)
				}
			}
			header := lines[1]
			if got, want := strings.Index(row, tt.want[3]), strings.Index(header, "TARGET"); got != want {
				t.Errorf("target cell starts at column %d, TARGET header at %d:\n%s", got, want, buf.String())
			}
		})
	}
}

// failingWriter returns an error after N successful writes. Used to simulate
// broken pipes and full disks during table output.
type failingWriter struct {
	successes int
	calls     int
}

func (fw *failingWriter) Write(p []byte) (int, error) {
	fw.calls++
	if fw.calls > fw.successes {
		return 0, fmt.Errorf("simulated write failure")
	}
	return len(p), nil
}

func TestWriteTable_PropagatesWriteErrors(t *testing.T) {
	tests := []struct {
		name      string
		result    *Result
		successes int
	}{
		{
			name: "no changes fails on first write",
			result: &Result{
				Changes: []Change{},
				Summary: Summary{},
			},
			successes: 0,
		},
		{
			name: "with changes fails on first write",
			result: &Result{
				Changes: []Change{
					{Kind: Modified, Severity: SeverityInfo, Path: "K8s.server.version", Baseline: strPtr("1.31.0"), Target: strPtr("1.32.4")},
				},
				Summary: Summary{Modified: 1, Total: 1},
			},
			successes: 0,
		},
		{
			name: "with changes fails mid-stream after header succeeds",
			result: &Result{
				Changes: []Change{
					{Kind: Modified, Severity: SeverityInfo, Path: "K8s.server.version", Baseline: strPtr("1.31.0"), Target: strPtr("1.32.4")},
				},
				Summary: Summary{Modified: 1, Total: 1},
			},
			successes: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fw := &failingWriter{successes: tt.successes}
			err := WriteTable(fw, tt.result)
			if err == nil {
				t.Fatal("expected error from failing writer, got nil")
			}
			if !strings.Contains(err.Error(), "failed to write diff table output") {
				t.Errorf("expected wrapped error, got: %v", err)
			}
		})
	}
}

// The matcher observes fields in the same traversal as the diff, including
// unchanged paths, structured fields, and fields on only one side.
func TestSnapshotsMatchingPaths(t *testing.T) {
	base := makeSnapshot(makeMeasurement(measurement.TypeK8s,
		measurement.Subtype{Name: "policy", Data: map[string]measurement.Reading{
			"driver.kernelModuleType": measurement.Str("open"),
			"driver.enabled":          measurement.Bool(true),
			"context.node":            measurement.Str("scalar-before"),
			"removed":                 measurement.Str(""),
		}, Context: map[string]string{"node": "same"},
			Items: []measurement.ItemEntry{{Data: map[string]measurement.Reading{"mtu": measurement.Int(1500)}}}},
		makeSubtype("workload-images", map[string]measurement.Reading{"coverage": measurement.Str("complete")})))
	target := makeSnapshot(makeMeasurement(measurement.TypeK8s,
		measurement.Subtype{Name: "policy", Data: map[string]measurement.Reading{
			"driver.kernelModuleType": measurement.Str("proprietary"),
			"driver.enabled":          measurement.Bool(true),
			"context.node":            measurement.Str("scalar-after"),
			"added":                   measurement.Str(""),
		}, Context: map[string]string{"node": "same"},
			Items: []measurement.ItemEntry{
				{Data: map[string]measurement.Reading{"mtu": measurement.Int(9000)}},
				{Context: map[string]string{"name": "new"}},
			}},
		makeSubtype("workload-images", map[string]measurement.Reading{"coverage": measurement.Str("complete")})))
	full := Snapshots(base, target)
	tests := []struct {
		name    string
		paths   []string
		want    int
		invalid bool
	}{
		{name: "unfiltered", want: full.Summary.Total},
		{name: "exact unchanged", paths: []string{"K8s.policy.driver.enabled"}},
		{name: "modified", paths: []string{"K8s.policy.driver.kernelModuleType"}, want: 1},
		{name: "added and removed", paths: []string{"K8s.policy.added", "K8s.policy.removed"}, want: 2},
		{name: "duplicates", paths: []string{"K8s.policy.added", "K8s.policy.added"}, want: 1},
		{name: "quoted data distinct from context", paths: []string{`K8s.policy["context.node"]`}, want: 1},
		{name: "context unchanged", paths: []string{"K8s.policy.context.node"}},
		{name: "item leaves and length", paths: []string{"K8s.policy.items[0].data.mtu", "K8s.policy.items.length", "K8s.policy.items[1].context.name"}, want: 3},
		{name: "not a prefix or glob", paths: []string{"K8s.policy.driver.*"}, invalid: true},
		{name: "unknown alongside known", paths: []string{"K8s.policy.driver.enabled", "K8s.policy.typo"}, invalid: true},
		{name: "excluded observation", paths: []string{"K8s.workload-images.coverage"}, invalid: true},
		{name: "empty", paths: []string{""}, invalid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, count, err := SnapshotsMatchingPaths(t.Context(), base, target, tt.paths)
			if tt.invalid {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				if got != nil || count != 0 {
					t.Fatalf("invalid result = %v, %d", got, count)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, full) || count != tt.want {
				t.Fatalf("full report or count changed: got %+v, count %d, want %+v, count %d", got, count, full, tt.want)
			}
		})
	}
}

func TestSnapshotsMatchingPathsTopology(t *testing.T) {
	folded, items := collidingCluster()
	base := topologySnap(folded, nil, false)
	target := topologySnap(folded, items, true)
	// The mixed-vintage comparison drops the item representation. A path
	// that is present on disk but not in the comparison must not pass.
	_, _, err := SnapshotsMatchingPaths(t.Context(), base, target, []string{"NodeTopology.label.items[0].context.key"})
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
}

func TestSnapshotsMatchingPathsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	snap := makeSnapshot(makeMeasurement(measurement.TypeK8s))
	got, count, err := SnapshotsMatchingPaths(ctx, snap, snap, []string{"K8s.policy.driver.enabled"})
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	if got != nil || count != 0 {
		t.Fatalf("canceled result = %v, %d", got, count)
	}
}

func TestSnapshotsMatchingPathsEmptyItemList(t *testing.T) {
	absent := makeSnapshot(makeMeasurement(measurement.TypeK8s))
	empty := makeSnapshot(makeMeasurement(measurement.TypeK8s,
		measurement.Subtype{Name: "policy", Items: []measurement.ItemEntry{}}))
	nonempty := makeSnapshot(makeMeasurement(measurement.TypeK8s,
		measurement.Subtype{Name: "policy", Items: []measurement.ItemEntry{{Context: map[string]string{"name": "one"}}}}))
	for _, tt := range []struct {
		name         string
		base, target *snapshotter.Snapshot
		count        int
		invalid      bool
	}{
		{name: "shared explicit empty", base: empty, target: empty},
		{name: "empty subtype added", base: absent, target: empty, invalid: true},
		{name: "empty subtype removed", base: empty, target: absent, invalid: true},
		{name: "nonempty subtype added", base: absent, target: nonempty, count: 1},
		{name: "nonempty subtype removed", base: nonempty, target: absent, count: 1},
		{name: "shared count changes to empty", base: nonempty, target: empty, count: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, count, err := SnapshotsMatchingPaths(t.Context(), tt.base, tt.target, []string{"K8s.policy.items.length"})
			if tt.invalid {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				if got != nil || count != 0 {
					t.Fatalf("invalid result = %v, %d", got, count)
				}
				return
			}
			if err != nil || count != tt.count || !reflect.DeepEqual(got, Snapshots(tt.base, tt.target)) {
				t.Fatalf("got %v, %d, %v; want full report and count %d", got, count, err, tt.count)
			}
		})
	}
}

func TestSnapshotsMatchingPathsAmbiguous(t *testing.T) {
	// Both subtype/key combinations render the same dotted report path.
	// One field is unchanged, so inspecting just changes cannot detect this.
	makeSide := func(value string) *snapshotter.Snapshot {
		return makeSnapshot(makeMeasurement(measurement.TypeSystemD,
			makeSubtype("svc", map[string]measurement.Reading{"service.ActiveState": measurement.Str(value)}),
			makeSubtype("svc.service", map[string]measurement.Reading{"ActiveState": measurement.Str("active")})))
	}
	base, target := makeSide("before"), makeSide("after")
	full := Snapshots(base, target)
	if full.Summary.Total != 1 || full.Changes[0].Path != "SystemD.svc.service.ActiveState" {
		t.Fatalf("unexpected unfiltered change: %+v", full)
	}
	got, count, err := SnapshotsMatchingPaths(t.Context(), base, target, []string{"SystemD.svc.service.ActiveState"})
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	if !strings.Contains(err.Error(), "matches multiple compared fields") || got != nil || count != 0 {
		t.Fatalf("ambiguous result = %v, %d, %v", got, count, err)
	}
}

func TestSnapshotsMatchingPathsDuplicateNames(t *testing.T) {
	svc := func(value string) measurement.Subtype {
		return measurement.Subtype{
			Name: "svc",
			Data: map[string]measurement.Reading{
				"ActiveState":  measurement.Str(value),
				"context.node": measurement.Str(value),
			},
			Context: map[string]string{"unit": value},
			Items:   []measurement.ItemEntry{{Data: map[string]measurement.Reading{"pid": measurement.Str(value)}}},
		}
	}
	dotted := makeSubtype("svc.service", map[string]measurement.Reading{"ActiveState": measurement.Str("active")})
	other := makeSubtype("svc2", map[string]measurement.Reading{"ActiveState": measurement.Str("active")})
	systemd := func(subtypes ...measurement.Subtype) *measurement.Measurement {
		return makeMeasurement(measurement.TypeSystemD, subtypes...)
	}
	k8s := makeMeasurement(measurement.TypeK8s,
		makeSubtype("server", map[string]measurement.Reading{"version": measurement.Str("1.33")}))

	single := makeSnapshot(k8s, systemd(svc("active"), dotted, other))
	// The last copy matches single, so the comparison reports no change even
	// though the first copy differs.
	repeatedSubtype := makeSnapshot(k8s, systemd(svc("failed"), svc("active"), dotted, other))
	repeatedType := makeSnapshot(k8s, systemd(svc("failed"), dotted, other), systemd(svc("active"), dotted, other))
	noSystemD := makeSnapshot(k8s)
	// The comparison excludes workload-images, so its repeated copies can't
	// make a sibling's identical path ambiguous.
	images := makeSubtype(measurement.SubtypeK8sWorkloadImages, map[string]measurement.Reading{"cache.state": measurement.Str("warm")})
	repeatedImages := makeSnapshot(makeMeasurement(measurement.TypeK8s, images, images,
		makeSubtype(measurement.SubtypeK8sWorkloadImages+".cache", map[string]measurement.Reading{"state": measurement.Str("warm")})))

	tests := []struct {
		name         string
		base, target *snapshotter.Snapshot
		path         string
		invalid      bool
	}{
		{name: "subtype repeats in target", base: single, target: repeatedSubtype, path: "SystemD.svc.ActiveState", invalid: true},
		{name: "subtype repeats in baseline", base: repeatedSubtype, target: single, path: "SystemD.svc.ActiveState", invalid: true},
		{name: "subtype repeats in both", base: repeatedSubtype, target: repeatedSubtype, path: "SystemD.svc.ActiveState", invalid: true},
		{name: "quoted key under repeated subtype", base: single, target: repeatedSubtype, path: `SystemD.svc["context.node"]`, invalid: true},
		{name: "context under repeated subtype", base: single, target: repeatedSubtype, path: "SystemD.svc.context.unit", invalid: true},
		{name: "item under repeated subtype", base: single, target: repeatedSubtype, path: "SystemD.svc.items[0].data.pid", invalid: true},
		{name: "item count under repeated subtype", base: single, target: repeatedSubtype, path: "SystemD.svc.items.length", invalid: true},
		{name: "subtype repeats in added measurement", base: noSystemD, target: repeatedSubtype, path: "SystemD.svc.ActiveState", invalid: true},
		{name: "type repeats in target", base: single, target: repeatedType, path: "SystemD.svc.ActiveState", invalid: true},
		{name: "type repeats in baseline", base: repeatedType, target: single, path: "SystemD.svc2.ActiveState", invalid: true},
		{name: "sibling of repeated subtype", base: single, target: repeatedSubtype, path: "SystemD.svc2.ActiveState"},
		{name: "dotted name that extends repeated subtype", base: single, target: repeatedSubtype, path: "SystemD.svc.service.ActiveState"},
		{name: "sibling of repeated excluded subtype", base: repeatedImages, target: repeatedImages, path: "K8s.workload-images.cache.state"},
		{name: "other type than repeated", base: single, target: repeatedType, path: "K8s.server.version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, count, err := SnapshotsMatchingPaths(t.Context(), tt.base, tt.target, []string{tt.path})
			if tt.invalid {
				errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "repeats within one snapshot")
				if got != nil || count != 0 {
					t.Fatalf("invalid result = %v, %d", got, count)
				}
				return
			}
			if err != nil || count != 0 || !reflect.DeepEqual(got, Snapshots(tt.base, tt.target)) {
				t.Fatalf("got %v, %d, %v; want the full report and count 0", got, count, err)
			}
		})
	}
}
