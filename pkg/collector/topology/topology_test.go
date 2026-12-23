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
	"fmt"
	"regexp"
	"strings"
	"testing"

	"aicr.run/pkg/measurement"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

const effectNoSchedule = "NoSchedule"

func makeNode(name string, taints []corev1.Taint, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
		Spec: corev1.NodeSpec{
			Taints: taints,
		},
	}
}

func newFakeCollector(nodes []*corev1.Node, maxNodes int) *Collector {
	objects := make([]runtime.Object, len(nodes))
	for i, n := range nodes {
		objects[i] = n
	}
	return &Collector{
		ClientSet:        fake.NewClientset(objects...),
		MaxNodesPerEntry: maxNodes,
	}
}

func TestCollect(t *testing.T) {
	tests := []struct {
		name             string
		nodes            []*corev1.Node
		maxNodesPerEntry int
		wantNodeCount    int
		wantTaintCount   int
		wantLabelCount   int
		checkFn          func(t *testing.T, m *measurement.Measurement)
	}{
		{
			name:           "empty cluster",
			nodes:          nil,
			wantNodeCount:  0,
			wantTaintCount: 0,
			wantLabelCount: 0,
		},
		{
			name: "single node with taint and labels",
			nodes: []*corev1.Node{
				makeNode("node-1",
					[]corev1.Taint{
						{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule},
					},
					map[string]string{
						"kubernetes.io/arch": "amd64",
						"node-role":          "worker",
					},
				),
			},
			wantNodeCount:  1,
			wantTaintCount: 1,
			wantLabelCount: 2,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				if !taintSt.Has("nvidia.com/gpu") {
					t.Error("expected taint key nvidia.com/gpu")
				}

				labelSt := m.GetSubtype("label")
				if labelSt == nil {
					t.Fatal("missing label subtype")
				}
				if !labelSt.Has("kubernetes.io/arch") {
					t.Error("expected label key kubernetes.io/arch")
				}
				if !labelSt.Has("node-role") {
					t.Error("expected label key node-role")
				}
			},
		},
		{
			name: "multi-node shared taints aggregated",
			nodes: []*corev1.Node{
				makeNode("node-a",
					[]corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}},
					nil,
				),
				makeNode("node-b",
					[]corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}},
					nil,
				),
			},
			wantNodeCount:  2,
			wantTaintCount: 1,
			wantLabelCount: 0,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				val, err := taintSt.GetString("nvidia.com/gpu")
				if err != nil {
					t.Fatalf("expected taint key nvidia.com/gpu: %v", err)
				}
				parts := strings.SplitN(val, "|", 3)
				if len(parts) != 3 {
					t.Fatalf("expected 3 pipe-separated parts, got %d: %q", len(parts), val)
				}
				nodes := strings.Split(parts[2], ",")
				if len(nodes) != 2 {
					t.Errorf("expected 2 nodes, got %d: %q", len(nodes), parts[2])
				}
				if parts[0] != effectNoSchedule {
					t.Errorf("expected effect NoSchedule, got %q", parts[0])
				}
			},
		},
		{
			name: "same taint key different effects are separate",
			nodes: []*corev1.Node{
				makeNode("node-1",
					[]corev1.Taint{
						{Key: "dedicated", Value: "system-workload", Effect: corev1.TaintEffectNoSchedule},
						{Key: "dedicated", Value: "system-workload", Effect: corev1.TaintEffectNoExecute},
					},
					nil,
				),
			},
			wantNodeCount:  1,
			wantTaintCount: 2,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				if !taintSt.Has("dedicated.NoSchedule") {
					t.Error("expected disambiguated taint key dedicated.NoSchedule")
				}
				if !taintSt.Has("dedicated.NoExecute") {
					t.Error("expected disambiguated taint key dedicated.NoExecute")
				}

				// Disambiguated keys: effect in key suffix, NOT in value
				// Format: "value|node1,node2,..." (2 parts, no effect prefix)
				for _, key := range []string{"dedicated.NoSchedule", "dedicated.NoExecute"} {
					val, err := taintSt.GetString(key)
					if err != nil {
						t.Fatalf("missing key %s: %v", key, err)
					}
					parts := strings.SplitN(val, "|", 3)
					if len(parts) != 2 {
						t.Errorf("key %s: expected 2 pipe-separated parts (value|nodes), got %d: %q", key, len(parts), val)
					}
					if parts[0] != "system-workload" {
						t.Errorf("key %s: expected value system-workload, got %q", key, parts[0])
					}
				}
			},
		},
		{
			name: "taint with value",
			nodes: []*corev1.Node{
				makeNode("node-1",
					[]corev1.Taint{
						{Key: "dedicated", Value: "gpu-workload", Effect: corev1.TaintEffectNoSchedule},
					},
					nil,
				),
			},
			wantNodeCount:  1,
			wantTaintCount: 1,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				val, err := taintSt.GetString("dedicated")
				if err != nil {
					t.Fatalf("expected taint key dedicated: %v", err)
				}
				parts := strings.SplitN(val, "|", 3)
				if len(parts) != 3 {
					t.Fatalf("expected 3 parts, got %d: %q", len(parts), val)
				}
				if parts[0] != effectNoSchedule {
					t.Errorf("expected effect NoSchedule, got %q", parts[0])
				}
				if parts[1] != "gpu-workload" {
					t.Errorf("expected value gpu-workload, got %q", parts[1])
				}
			},
		},
		{
			name: "empty taint value",
			nodes: []*corev1.Node{
				makeNode("node-1",
					[]corev1.Taint{
						{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoSchedule},
					},
					nil,
				),
			},
			wantNodeCount:  1,
			wantTaintCount: 1,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				val, err := taintSt.GetString("node.kubernetes.io/not-ready")
				if err != nil {
					t.Fatalf("expected taint key: %v", err)
				}
				parts := strings.SplitN(val, "|", 3)
				if len(parts) != 3 {
					t.Fatalf("expected 3 parts, got %d: %q", len(parts), val)
				}
				if parts[1] != "" {
					t.Errorf("expected empty value between pipes, got %q", parts[1])
				}
			},
		},
		{
			name: "max nodes per entry truncation",
			nodes: []*corev1.Node{
				makeNode("node-a",
					[]corev1.Taint{{Key: "gpu", Effect: corev1.TaintEffectNoSchedule}},
					nil,
				),
				makeNode("node-b",
					[]corev1.Taint{{Key: "gpu", Effect: corev1.TaintEffectNoSchedule}},
					nil,
				),
				makeNode("node-c",
					[]corev1.Taint{{Key: "gpu", Effect: corev1.TaintEffectNoSchedule}},
					nil,
				),
			},
			maxNodesPerEntry: 2,
			wantNodeCount:    3,
			wantTaintCount:   1,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				taintSt := m.GetSubtype("taint")
				if taintSt == nil {
					t.Fatal("missing taint subtype")
				}
				val, err := taintSt.GetString("gpu")
				if err != nil {
					t.Fatalf("expected taint key gpu: %v", err)
				}
				if !strings.Contains(val, "(+1 more)") {
					t.Errorf("expected truncation marker (+1 more), got %q", val)
				}
			},
		},
		{
			name: "labels with empty value",
			nodes: []*corev1.Node{
				makeNode("node-1", nil,
					map[string]string{
						"node-role.kubernetes.io/control-plane": "",
					},
				),
			},
			wantNodeCount:  1,
			wantTaintCount: 0,
			wantLabelCount: 1,
			checkFn: func(t *testing.T, m *measurement.Measurement) {
				t.Helper()
				labelSt := m.GetSubtype("label")
				if labelSt == nil {
					t.Fatal("missing label subtype")
				}
				val, err := labelSt.GetString("node-role.kubernetes.io/control-plane")
				if err != nil {
					t.Fatalf("expected label key: %v", err)
				}
				parts := strings.SplitN(val, "|", 2)
				if len(parts) != 2 {
					t.Fatalf("expected 2 parts, got %d: %q", len(parts), val)
				}
				if parts[0] != "" {
					t.Errorf("expected empty value between pipes, got %q", parts[0])
				}
			},
		},
		{
			// Issue #2003: synthesized "zone.us-west" collides with the
			// literal label of that name; one reading is dropped.
			name: "label key collides with a disambiguated key",
			nodes: []*corev1.Node{
				makeNode("gpu-a", nil,
					map[string]string{
						"zone":         "us-west",
						"zone.us-west": "true",
					},
				),
				makeNode("gpu-b", nil,
					map[string]string{
						"zone":         "us-east",
						"zone.us-west": "true",
					},
				),
			},
			wantNodeCount:  2,
			wantTaintCount: 0,
			// {zone,us-west}, {zone,us-east}, {zone.us-west,true}
			wantLabelCount: 3,
		},
		{
			// Issue #2003: encodeTaints counts per Key but disambiguates with
			// Effect, so both entries synthesize "dedicated.NoSchedule".
			name: "same taint key and effect with different values",
			nodes: []*corev1.Node{
				makeNode("node-1",
					[]corev1.Taint{
						{Key: "dedicated", Value: "team-a", Effect: corev1.TaintEffectNoSchedule},
					},
					nil,
				),
				makeNode("node-2",
					[]corev1.Taint{
						{Key: "dedicated", Value: "team-b", Effect: corev1.TaintEffectNoSchedule},
					},
					nil,
				),
			},
			wantNodeCount: 2,
			// {dedicated,NoSchedule,team-a}, {dedicated,NoSchedule,team-b}
			wantTaintCount: 2,
			wantLabelCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeCollector(tt.nodes, tt.maxNodesPerEntry)

			m, err := c.Collect(context.Background())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if m.Type != measurement.TypeNodeTopology {
				t.Errorf("expected type %s, got %s", measurement.TypeNodeTopology, m.Type)
			}

			summarySt := m.GetSubtype("summary")
			if summarySt == nil {
				t.Fatal("missing summary subtype")
			}

			nodeCount, err := summarySt.GetInt64("node-count")
			if err != nil {
				t.Fatalf("missing node-count: %v", err)
			}
			if int(nodeCount) != tt.wantNodeCount {
				t.Errorf("node-count = %d, want %d", nodeCount, tt.wantNodeCount)
			}

			taintCount, err := summarySt.GetInt64("taint-count")
			if err != nil {
				t.Fatalf("missing taint-count: %v", err)
			}
			if int(taintCount) != tt.wantTaintCount {
				t.Errorf("taint-count = %d, want %d", taintCount, tt.wantTaintCount)
			}

			if tt.wantLabelCount > 0 {
				labelCount, err := summarySt.GetInt64("label-count")
				if err != nil {
					t.Fatalf("missing label-count: %v", err)
				}
				if int(labelCount) != tt.wantLabelCount {
					t.Errorf("label-count = %d, want %d", labelCount, tt.wantLabelCount)
				}
			}

			if tt.checkFn != nil {
				tt.checkFn(t, m)
			}
		})
	}
}

func TestCollectContextCanceled(t *testing.T) {
	c := newFakeCollector(nil, 0)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Collect(ctx)
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestTaintEncoding(t *testing.T) {
	node := makeNode("worker-1",
		[]corev1.Taint{
			{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule},
		},
		nil,
	)
	c := newFakeCollector([]*corev1.Node{node}, 0)

	m, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	taintSt := m.GetSubtype("taint")
	if taintSt == nil {
		t.Fatal("missing taint subtype")
	}

	val, err := taintSt.GetString("nvidia.com/gpu")
	if err != nil {
		t.Fatalf("missing taint key: %v", err)
	}

	// Format: effect|value|node1,node2,...
	parts := strings.SplitN(val, "|", 3)
	if len(parts) != 3 {
		t.Fatalf("expected 3 pipe-separated parts, got %d: %q", len(parts), val)
	}
	if parts[0] != effectNoSchedule {
		t.Errorf("effect = %q, want NoSchedule", parts[0])
	}
	if parts[1] != "present" {
		t.Errorf("value = %q, want present", parts[1])
	}
	if parts[2] != "worker-1" {
		t.Errorf("nodes = %q, want worker-1", parts[2])
	}
}

func TestLabelEncoding(t *testing.T) {
	node := makeNode("worker-1", nil,
		map[string]string{
			"kubernetes.io/arch": "amd64",
		},
	)
	c := newFakeCollector([]*corev1.Node{node}, 0)

	m, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	labelSt := m.GetSubtype("label")
	if labelSt == nil {
		t.Fatal("missing label subtype")
	}

	val, err := labelSt.GetString("kubernetes.io/arch")
	if err != nil {
		t.Fatalf("missing label key: %v", err)
	}

	// Format: value|node1,node2,...
	parts := strings.SplitN(val, "|", 2)
	if len(parts) != 2 {
		t.Fatalf("expected 2 pipe-separated parts, got %d: %q", len(parts), val)
	}
	if parts[0] != "amd64" {
		t.Errorf("value = %q, want amd64", parts[0])
	}
	if parts[1] != "worker-1" {
		t.Errorf("nodes = %q, want worker-1", parts[1])
	}
}

// TestIsTruncatedNodeListRoundTrip pins the truncation detector to
// formatNodeList's actual output, so a change to the suffix wording breaks
// this test instead of silently failing open in consumers that must reject
// truncated membership lists (pkg/constraints' node-set form, issue #1755).
func TestIsTruncatedNodeListRoundTrip(t *testing.T) {
	nodes := []string{"node-a", "node-b", "node-c"}

	tests := []struct {
		name          string
		maxNodes      int
		wantTruncated bool
	}{
		{"truncated below count", 2, true},
		{"no limit", 0, false},
		{"limit equals count", 3, false},
		{"limit above count", 4, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded := formatNodeList(nodes, tt.maxNodes)
			if got := IsTruncatedNodeList(encoded); got != tt.wantTruncated {
				t.Errorf("IsTruncatedNodeList(%q) = %v, want %v", encoded, got, tt.wantTruncated)
			}
		})
	}
}

func TestCollectHighCardinalityCollapseBoundary(t *testing.T) {
	// 64 distinct values stays uncollapsed; 65 distinct values collapses.
	const bound = 64
	nodes := make([]*corev1.Node, 0, bound+1)
	for i := range bound + 1 {
		lbls := map[string]string{
			"role":       "gpu",
			"over-bound": fmt.Sprintf("val-%03d", i),
		}
		if i < bound {
			lbls["at-bound"] = fmt.Sprintf("val-%03d", i)
		}
		nodes = append(nodes, makeNode(fmt.Sprintf("node-%03d", i), nil, lbls))
	}

	m, err := newFakeCollector(nodes, 0).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	labelSt := m.GetSubtype("label")
	readings, err := LabelReadings(labelSt)
	if err != nil {
		t.Fatalf("LabelReadings() error = %v", err)
	}

	var atBoundCount int
	var overBound *LabelReading
	for i := range readings {
		r := &readings[i]
		switch r.Key {
		case "at-bound":
			if r.Collapsed {
				t.Errorf("at-bound (64 distinct values) should not collapse")
			}
			atBoundCount++
		case "over-bound":
			if !r.Collapsed {
				t.Errorf("over-bound (65 distinct values) should collapse")
			}
			overBound = r
		}
	}
	if atBoundCount != bound {
		t.Errorf("at-bound readings = %d, want %d", atBoundCount, bound)
	}
	if overBound == nil {
		t.Fatal("missing collapsed over-bound reading")
	}
	if overBound.NodeCount != bound+1 || overBound.DistinctValues != bound+1 ||
		overBound.MinNodesPerValue != 1 || overBound.MaxNodesPerValue != 1 {

		t.Errorf("over-bound summary = %+v, want count=65 distinct=65 min=1 max=1", *overBound)
	}
	for k := range labelSt.Data {
		if strings.HasPrefix(k, "over-bound") {
			t.Errorf("collapsed key %q must not appear in legacy Data", k)
		}
	}
}

func TestCollectNodeGroupsStableAndExact(t *testing.T) {
	// Two identical GPU nodes with distinct collapsed hostnames share one group;
	// a CPU node forms a second group. Reversing node order yields identical IDs.
	makeNodes := func(reverse bool) []*corev1.Node {
		list := []*corev1.Node{
			makeNode("gpu-01",
				[]corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}},
				map[string]string{"pool": "gpu", "zone": "us-east-1a", "kubernetes.io/hostname": "gpu-01"}),
			makeNode("gpu-02",
				[]corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}},
				map[string]string{"pool": "gpu", "zone": "us-east-1a", "kubernetes.io/hostname": "gpu-02"}),
			makeNode("cpu-01", nil,
				map[string]string{"pool": "cpu", "zone": "us-east-1a", "kubernetes.io/hostname": "cpu-01"}),
		}
		if reverse {
			list[0], list[2] = list[2], list[0]
		}
		return list
	}

	c1 := newFakeCollector(makeNodes(false), 0)
	c1.MaxDistinctValues = 2 // collapses kubernetes.io/hostname (3 distinct values)
	m1, err := c1.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(1) error = %v", err)
	}

	c2 := newFakeCollector(makeNodes(true), 0)
	c2.MaxDistinctValues = 2
	m2, err := c2.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect(2) error = %v", err)
	}

	g1, err := GroupReadings(m1.GetSubtype("group"))
	if err != nil {
		t.Fatalf("GroupReadings(1) error = %v", err)
	}
	g2, err := GroupReadings(m2.GetSubtype("group"))
	if err != nil {
		t.Fatalf("GroupReadings(2) error = %v", err)
	}
	if len(g1) != 2 || len(g2) != 2 {
		t.Fatalf("groups = %d / %d, want 2", len(g1), len(g2))
	}
	for i := range g1 {
		if g1[i].ID != g2[i].ID || g1[i].NodeCount != g2[i].NodeCount {
			t.Errorf("group[%d] not stable across node order: %+v vs %+v", i, g1[i], g2[i])
		}
	}

	for _, g := range g1 {
		if !regexp.MustCompile(`^g-[0-9a-f]{12}$`).MatchString(g.ID) {
			t.Errorf("group id %q is not g- followed by 12 hex characters", g.ID)
		}
	}

	// Verify group count in summary and exact node-count sum across label readings.
	groupCount, err := m1.GetSubtype("summary").GetInt64("group-count")
	if err != nil || groupCount != 2 {
		t.Errorf("summary.group-count = %d (err=%v), want 2", groupCount, err)
	}
	byID := map[string]GroupReading{}
	for _, g := range g1 {
		byID[g.ID] = g
	}
	labels, err := LabelReadings(m1.GetSubtype("label"))
	if err != nil {
		t.Fatalf("LabelReadings() error = %v", err)
	}
	for _, r := range labels {
		if r.Collapsed {
			continue
		}
		sum := 0
		for _, gid := range r.Groups {
			sum += byID[gid].NodeCount
		}
		if sum != r.NodeCount {
			t.Errorf("label %s=%s: group sum %d != node-count %d", r.Key, r.Value, sum, r.NodeCount)
		}
	}
}

func TestCollectLargeClustersFitUnderConfigMapLimit(t *testing.T) {
	cases := []struct {
		name      string
		gpuNodes  int
		cpuNodes  int
		cliques   int
		maxYAMLKB int
	}{
		{name: "300-node B300 cluster", gpuNodes: 300, cpuNodes: 12, cliques: 18, maxYAMLKB: 128},
		{name: "2677-node GB300 cluster", gpuNodes: 2499, cpuNodes: 178, cliques: 142, maxYAMLKB: 150},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			total := tc.gpuNodes + tc.cpuNodes
			nodes := make([]*corev1.Node, 0, total)
			for i := range total {
				isGPU := i < tc.gpuNodes
				lbls := map[string]string{
					"kubernetes.io/hostname":           fmt.Sprintf("node-%04d", i),
					"topology.wekafs.csi/node":         fmt.Sprintf("weka-%04d", i),
					"topology.csi.weka.io/node":        fmt.Sprintf("weka-csi-%04d", i),
					"nvidia.com/gfd.timestamp":         fmt.Sprintf("%d", 1700000000+i),
					"k8saas.nvidia.com/uncordon-ts":    fmt.Sprintf("%d", 1700000000+(i%300)),
					"kubernetes.io/os":                 "linux",
					"topology.kubernetes.io/region":    "us-west-2",
					"topology.kubernetes.io/zone":      fmt.Sprintf("us-west-2%c", 'a'+(i%3)),
					"node.kubernetes.io/instance-type": "gpu_4x_gb300_metal",
					"nvidia.com/cuda.driver.major":     "580",
					"nvidia.com/cuda.driver.minor":     "12",
					"nvidia.com/cuda.runtime.major":    "12",
					"nvidia.com/cuda.runtime.minor":    "8",
				}
				var taints []corev1.Taint
				if isGPU {
					lbls["kubernetes.io/arch"] = "arm64"
					lbls["nvidia.com/gpu.present"] = "true"
					lbls["nvidia.com/gpu.product"] = "NVIDIA-GB300"
					lbls["nvidia.com/gpu.count"] = "4"
					lbls["nvidia.com/gpu.clique"] = fmt.Sprintf("clique-%03d", i%tc.cliques)
					taints = []corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}}
				} else {
					lbls["kubernetes.io/arch"] = "amd64"
					lbls["node.kubernetes.io/instance-type"] = "cpu_standard"
				}
				nodes = append(nodes, makeNode(fmt.Sprintf("node-%04d", i), taints, lbls))
			}

			m, err := newFakeCollector(nodes, 0).Collect(context.Background())
			if err != nil {
				t.Fatalf("Collect() error = %v", err)
			}
			yamlBytes, err := yaml.Marshal(m)
			if err != nil {
				t.Fatalf("yaml.Marshal() error = %v", err)
			}
			t.Logf("%s: NodeTopology YAML = %d bytes (%.1f KiB)", tc.name, len(yamlBytes), float64(len(yamlBytes))/1024)
			if len(yamlBytes) > tc.maxYAMLKB*1024 {
				t.Errorf("NodeTopology YAML = %d bytes, want <= %d KiB", len(yamlBytes), tc.maxYAMLKB)
			}
			if len(yamlBytes) >= 1<<20 {
				t.Errorf("NodeTopology YAML = %d bytes, exceeds 1 MiB ConfigMap limit", len(yamlBytes))
			}

			// Verify collapsed clique summary on the 2677-node cluster.
			if tc.cliques > 64 {
				readings, err := LabelReadings(m.GetSubtype("label"))
				if err != nil {
					t.Fatalf("LabelReadings() error = %v", err)
				}
				var clique *LabelReading
				for i := range readings {
					if readings[i].Key == "nvidia.com/gpu.clique" {
						clique = &readings[i]
						break
					}
				}
				if clique == nil || !clique.Collapsed || clique.DistinctValues != tc.cliques || clique.NodeCount != tc.gpuNodes {
					t.Errorf("clique summary = %+v, want collapsed distinct=%d nodes=%d", clique, tc.cliques, tc.gpuNodes)
				}
			}
		})
	}
}

func TestCollectGroupSamplesAreCapped(t *testing.T) {
	// Twelve identical nodes form one group; the default sample cap is 5 names.
	nodes := make([]*corev1.Node, 0, 12)
	for i := range 12 {
		nodes = append(nodes, makeNode(fmt.Sprintf("node-%02d", i), nil, map[string]string{"pool": "gpu"}))
	}
	m, err := newFakeCollector(nodes, 0).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	groups, err := GroupReadings(m.GetSubtype("group"))
	if err != nil {
		t.Fatalf("GroupReadings() error = %v", err)
	}
	if len(groups) != 1 || groups[0].NodeCount != 12 {
		t.Fatalf("groups = %+v, want one group of 12", groups)
	}
	if len(groups[0].SampleNodes) != 5 {
		t.Errorf("sample-nodes = %v, want 5 names", groups[0].SampleNodes)
	}
}

func TestCollectDefaultCapIsFive(t *testing.T) {
	t.Parallel()

	nodes := make([]*corev1.Node, 0, 8)
	for i := range 8 {
		nodes = append(nodes, makeNode(
			fmt.Sprintf("node-%02d", i),
			[]corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}},
			map[string]string{"kubernetes.io/os": "linux"},
		))
	}

	m, err := newFakeCollector(nodes, 0).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	labelReadings, err := LabelReadings(m.GetSubtype("label"))
	if err != nil {
		t.Fatalf("LabelReadings() error = %v", err)
	}
	if len(labelReadings) != 1 || !labelReadings[0].Truncated || len(labelReadings[0].Nodes) != 5 || labelReadings[0].NodeCount != 8 {
		t.Errorf("default label reading = %+v, want truncated=true len(Nodes)=5 NodeCount=8", labelReadings)
	}

	taintReadings, err := TaintReadings(m.GetSubtype("taint"))
	if err != nil {
		t.Fatalf("TaintReadings() error = %v", err)
	}
	if len(taintReadings) != 1 || !taintReadings[0].Truncated || len(taintReadings[0].Nodes) != 5 || taintReadings[0].NodeCount != 8 {
		t.Errorf("default taint reading = %+v, want truncated=true len(Nodes)=5 NodeCount=8", taintReadings)
	}

	groups, err := GroupReadings(m.GetSubtype("group"))
	if err != nil {
		t.Fatalf("GroupReadings() error = %v", err)
	}
	if len(groups) != 1 || len(groups[0].SampleNodes) != 5 || groups[0].NodeCount != 8 {
		t.Errorf("default group = %+v, want 1 group with 5 sample nodes and NodeCount=8", groups)
	}
}

func TestCollectHighLabelCountManyGroupsScaling(t *testing.T) {
	t.Parallel()

	// 160 labels per node with distinct label combinations near the node count
	// (200 nodes forming 200 distinct groups via 8 binary bits = 256 combinations).
	// Each shared label item lists every group carrying it, so NodeTopology scales
	// with (groups * labels per node) rather than staying bounded by sampleCap.
	const (
		nodeCount  = 200
		labelCount = 160
	)
	nodes := make([]*corev1.Node, 0, nodeCount)
	for i := range nodeCount {
		lbls := make(map[string]string, labelCount)
		for b := range 8 {
			if (i>>b)&1 == 1 {
				lbls[fmt.Sprintf("pool.example.com/bit-%d", b)] = "1"
			} else {
				lbls[fmt.Sprintf("pool.example.com/bit-%d", b)] = "0"
			}
		}
		for l := 8; l < labelCount; l++ {
			lbls[fmt.Sprintf("feature.example.com/f-%03d", l)] = "enabled"
		}
		nodes = append(nodes, makeNode(fmt.Sprintf("node-%04d", i), nil, lbls))
	}

	m, err := newFakeCollector(nodes, 0).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	groups, err := GroupReadings(m.GetSubtype("group"))
	if err != nil {
		t.Fatalf("GroupReadings() error = %v", err)
	}
	if len(groups) != nodeCount {
		t.Fatalf("got %d groups, want %d distinct groups", len(groups), nodeCount)
	}
	yamlBytes, err := yaml.Marshal(m)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	t.Logf("200 nodes x 160 labels x 200 groups: NodeTopology YAML = %d bytes (%.1f KiB)", len(yamlBytes), float64(len(yamlBytes))/1024)
	// Confirm that each shared label references all 200 groups (scaling with groups * labels).
	labelReadings, err := LabelReadings(m.GetSubtype("label"))
	if err != nil {
		t.Fatalf("LabelReadings() error = %v", err)
	}
	foundShared := false
	for _, r := range labelReadings {
		if r.Key == "feature.example.com/f-008" {
			foundShared = true
			if len(r.Groups) != nodeCount {
				t.Errorf("shared label references %d groups, want %d", len(r.Groups), nodeCount)
			}
		}
	}
	if !foundShared {
		t.Error("expected shared label feature.example.com/f-008 in readings")
	}
}

func TestCollectPinsCollapsedMinMaxSampleCapTaintGroupsAndGoldenID(t *testing.T) {
	t.Parallel()

	t.Run("uneven collapsed per-value counts pin min and max", func(t *testing.T) {
		t.Parallel()
		// 65 distinct values: val-00 has 1 node, val-01..val-63 have 2 nodes each,
		// val-64 has 5 nodes -> total 1 + 63*2 + 5 = 132 nodes, min=1, max=5.
		nodes := make([]*corev1.Node, 0, 132)
		idx := 0
		for v := range 65 {
			copies := 2
			switch v {
			case 0:
				copies = 1
			case 64:
				copies = 5
			}
			for range copies {
				nodes = append(nodes, makeNode(fmt.Sprintf("n-%03d", idx), nil, map[string]string{
					"example.com/shard": fmt.Sprintf("val-%02d", v),
				}))
				idx++
			}
		}
		m, err := newFakeCollector(nodes, 0).Collect(context.Background())
		if err != nil {
			t.Fatalf("Collect() error = %v", err)
		}
		readings, err := LabelReadings(m.GetSubtype("label"))
		if err != nil {
			t.Fatalf("LabelReadings() error = %v", err)
		}
		if len(readings) != 1 || !readings[0].Collapsed {
			t.Fatalf("readings = %+v, want 1 collapsed reading", readings)
		}
		r := readings[0]
		if r.NodeCount != 132 || r.DistinctValues != 65 || r.MinNodesPerValue != 1 || r.MaxNodesPerValue != 5 {
			t.Errorf("collapsed stats = (nodes=%d distinct=%d min=%d max=%d), want (132, 65, 1, 5)",
				r.NodeCount, r.DistinctValues, r.MinNodesPerValue, r.MaxNodesPerValue)
		}
	})

	t.Run("MaxNodesPerEntry=2 overrides default sample cap of 5", func(t *testing.T) {
		t.Parallel()
		nodes := make([]*corev1.Node, 0, 8)
		for i := range 8 {
			nodes = append(nodes, makeNode(fmt.Sprintf("node-%02d", i), nil, map[string]string{"kubernetes.io/os": "linux"}))
		}
		m, err := newFakeCollector(nodes, 2).Collect(context.Background())
		if err != nil {
			t.Fatalf("Collect() error = %v", err)
		}
		groups, err := GroupReadings(m.GetSubtype("group"))
		if err != nil {
			t.Fatalf("GroupReadings() error = %v", err)
		}
		if len(groups) != 1 || len(groups[0].SampleNodes) != 2 {
			t.Errorf("groups = %+v, want 1 group with exactly 2 sample nodes", groups)
		}
	})

	t.Run("taint groups and golden group ID stability", func(t *testing.T) {
		t.Parallel()
		nodes := []*corev1.Node{
			makeNode("gpu-01",
				[]corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}},
				map[string]string{"kubernetes.io/os": "linux", "nvidia.com/gpu.present": "true"},
			),
			makeNode("gpu-02",
				[]corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}},
				map[string]string{"kubernetes.io/os": "linux", "nvidia.com/gpu.present": "true"},
			),
		}
		m, err := newFakeCollector(nodes, 0).Collect(context.Background())
		if err != nil {
			t.Fatalf("Collect() error = %v", err)
		}
		groups, err := GroupReadings(m.GetSubtype("group"))
		if err != nil {
			t.Fatalf("GroupReadings() error = %v", err)
		}
		if len(groups) != 1 {
			t.Fatalf("got %d groups, want 1", len(groups))
		}
		// Pin the exact golden hash ID so any accidental change to group signature
		// encoding fails immediately.
		const wantGoldenID = "g-ee046b7ef224"
		if groups[0].ID != wantGoldenID {
			t.Errorf("golden group ID = %q, want %q", groups[0].ID, wantGoldenID)
		}
		taints, err := TaintReadings(m.GetSubtype("taint"))
		if err != nil {
			t.Fatalf("TaintReadings() error = %v", err)
		}
		if len(taints) != 1 || len(taints[0].Groups) != 1 || taints[0].Groups[0] != wantGoldenID {
			t.Errorf("taint groups = %+v, want [%s]", taints, wantGoldenID)
		}
	})
}

// TestAssignGroupIDsPrefixCollision pins that two signatures sharing a 12-hex
// prefix both get the full 64-hex ID, while a signature with a unique prefix
// keeps the short ID.
func TestAssignGroupIDsPrefixCollision(t *testing.T) {
	t.Parallel()

	shared := "0123456789ab"
	a := shared + strings.Repeat("a", 52)
	b := shared + strings.Repeat("b", 52)
	c := "fedcba987654" + strings.Repeat("c", 52)
	ids := assignGroupIDs(map[string]string{"sig-a": a, "sig-b": b, "sig-c": c})
	if ids["sig-a"] != "g-"+a {
		t.Errorf("sig-a ID = %q, want full hash %q", ids["sig-a"], "g-"+a)
	}
	if ids["sig-b"] != "g-"+b {
		t.Errorf("sig-b ID = %q, want full hash %q", ids["sig-b"], "g-"+b)
	}
	if ids["sig-c"] != "g-fedcba987654" {
		t.Errorf("sig-c ID = %q, want short prefix g-fedcba987654", ids["sig-c"])
	}
}
