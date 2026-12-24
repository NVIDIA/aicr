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

package constraints

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

const (
	optOutLabel = "gke-no-default-nvidia-gpu-device-plugin"
	mofed       = "network.nvidia.com/operator.mofed.wait"
)

// recaptureRemedy is the remedy named by both truncated-reading errors
// (the items path and the legacy Data path).
const recaptureRemedy = "recapture the snapshot with a current aicr"

// providerMeasurement builds the K8s "node" subtype the fingerprint reads to
// resolve service. Every helper in this file includes it because the
// evaluator now requires a resolvable service to pick the GPU-node universe
// label (issue #2359). Passing "" produces a K8s measurement with no
// provider, so unknown-service failure modes stay reachable in tests.
func providerMeasurement(provider string) *measurement.Measurement {
	data := map[string]measurement.Reading{}
	if provider != "" {
		data["provider"] = measurement.Str(provider)
	}
	return &measurement.Measurement{
		Type: measurement.TypeK8s,
		Subtypes: []measurement.Subtype{
			{Name: "node", Data: data},
		},
	}
}

// topologySnapshot builds a GKE-shaped snapshot carrying a NodeTopology label
// subtype with the given encoded entries (key -> "value|node1,node2,...").
// Delegates to topologySnapshotFor to keep the default path (GKE) and the
// per-service path in one implementation.
func topologySnapshot(labels map[string]string) *snapshotter.Snapshot {
	return topologySnapshotFor("gke", labels)
}

// topologySnapshotFor builds a snapshot with the given service provider and
// the given NodeTopology label entries. An empty provider omits the provider
// key entirely — the shape the "service unknown" fail-closed test needs.
func topologySnapshotFor(provider string, labels map[string]string) *snapshotter.Snapshot {
	data := make(map[string]measurement.Reading, len(labels))
	for k, v := range labels {
		data[k] = measurement.Str(v)
	}
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			providerMeasurement(provider),
			{
				Type: measurement.TypeNodeTopology,
				Subtypes: []measurement.Subtype{
					{Name: "label", Data: data},
				},
			},
		},
	}
}

// losslessTopologySnapshotFor is topologySnapshotFor in the lossless item
// encoding. Keys must be plain label keys, not the disambiguated
// "<key>.<value>" shape.
func losslessTopologySnapshotFor(provider string, labels map[string]string) *snapshotter.Snapshot {
	items := make([]labelItem, 0, len(labels))
	for k, v := range labels {
		value, nodes, _ := strings.Cut(v, "|")
		items = append(items, labelItem{k, value, nodes})
	}
	return itemsSnapshotFor(provider, items...)
}

// TestEvaluateGPUNodesLabel tests the node-set constraint form on GKE
// snapshots, including its fail-closed cases.
func TestEvaluateGPUNodesLabel(t *testing.T) {
	t.Parallel()

	positive := optOutLabel + "=true"
	negated := "!" + optOutLabel

	tests := []struct {
		name        string
		value       string
		labels      map[string]string
		lossless    bool // encode labels as items instead of legacy Data
		wantPassed  bool
		wantCode    errors.ErrorCode // "" means no error expected
		wantActual  string           // substring match; "" skips the check
		wantMessage string           // substring match on the error message; "" skips the check
	}{
		{
			name:  "positive passes when every GPU node is labeled",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a,gpu-b",
			},
			wantPassed: true,
			wantActual: "all 2 GPU node(s)",
		},
		{
			name:  "positive fails when one GPU node is unlabeled",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b,gpu-c",
				optOutLabel:                        "true|gpu-a,gpu-c",
			},
			wantPassed: false,
			wantActual: "1 of 3 GPU node(s) do not match " + optOutLabel + "=true: gpu-b",
		},
		{
			name:  "positive fails when the label is absent entirely",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
			},
			wantPassed: false,
			wantActual: "1 of 1 GPU node(s) do not match",
		},
		{
			name:  "positive fails on mixed values via disambiguated keys",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel + ".true":              "true|gpu-a",
				optOutLabel + ".false":             "false|gpu-b",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "positive passes across multiple accelerator types",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator.nvidia-h100-80gb": "nvidia-h100-80gb|gpu-a",
				"cloud.google.com/gke-accelerator.nvidia-l4":        "nvidia-l4|gpu-b",
				optOutLabel: "true|gpu-a,gpu-b",
			},
			wantPassed: true,
		},
		{
			name:  "positive ignores non-GPU nodes",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|gpu-a,system-b",
			},
			wantPassed: true,
			wantActual: "all 1 GPU node(s)",
		},
		{
			name:  "negated passes when no GPU node carries the key",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
			},
			lossless:   true,
			wantPassed: true,
			wantActual: "all 2 GPU node(s) match " + negated,
		},
		{
			name:  "negated fails when a GPU node carries the key",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-b",
			},
			lossless:   true,
			wantPassed: false,
			wantActual: "1 of 2 GPU node(s) do not match " + negated + ": gpu-b",
		},
		{
			name:  "negated ignores the key on non-GPU nodes",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|system-b",
			},
			lossless:   true,
			wantPassed: true,
		},
		{
			name:  "not-equals passes when GPU nodes lack the value or the key",
			value: optOutLabel + "!=true",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "false|gpu-a",
			},
			lossless:   true,
			wantPassed: true,
		},
		{
			name:  "notin fails when a GPU node carries a listed value",
			value: optOutLabel + " notin (true)",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-b",
			},
			lossless:   true,
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "in passes when every GPU node carries a listed value",
			value: optOutLabel + " in (a,b)",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel + ".a":                 "a|gpu-a",
				optOutLabel + ".b":                 "b|gpu-b",
			},
			wantPassed: true,
		},
		{
			name:  "bare key fails when a GPU node lacks the key",
			value: optOutLabel,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "false|gpu-a",
			},
			wantPassed: false,
			wantActual: "1 of 2 GPU node(s) do not match " + optOutLabel + ": gpu-b",
		},
		{
			name:  "greater-than compares integer label values",
			value: "nvidia.com/gpu.count>4",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				"nvidia.com/gpu.count.8":           "8|gpu-a",
				"nvidia.com/gpu.count.4":           "4|gpu-b",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "comma-joined requirements must all hold",
			value: positive + "," + mofed + "=false",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a,gpu-b",
				mofed:                              "false|gpu-a",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "negated passes on a Data-only snapshot when no GPU node carries the key",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
			},
			wantPassed: true,
		},
		{
			name:  "not-equals in a joined selector fails on a Data-only snapshot",
			value: positive + "," + mofed + "!=true",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a,gpu-b",
				mofed:                              "true|gpu-b",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "empty GPU universe fails closed for the positive form",
			value: positive,
			labels: map[string]string{
				optOutLabel: "true|node-a",
			},
			wantCode: errors.ErrCodeNotFound,
		},
		{
			name:  "empty GPU universe fails closed for the negated form",
			value: negated,
			labels: map[string]string{
				"kubernetes.io/os": "linux|node-a",
			},
			wantCode: errors.ErrCodeNotFound,
		},
		{
			name:  "truncated universe reading fails closed",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b (+3 more)",
				optOutLabel:                        "true|gpu-a,gpu-b",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "truncated target reading fails closed for the positive form",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a (+1 more)",
			},
			wantCode:    errors.ErrCodeInvalidRequest,
			wantMessage: recaptureRemedy,
		},
		{
			name:  "truncated target reading fails closed for the negated form",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a (+1 more)",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "disambiguated prefix from a different label key is not misattributed",
			value: optOutLabel,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				// A distinct label key that happens to extend the target key
				// with a dot: its decoded value ("on") does not equal the key
				// suffix ("mode"), so it must not count as the target label.
				optOutLabel + ".mode": "on|gpu-a",
			},
			wantPassed: false,
			wantActual: "gpu-a",
		},
		{
			name:  "single dotted-shape entry without the plain key is ambiguous",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				// A lone "<key>.true"="true" entry with the plain key absent
				// is either a distinct label or the surviving remnant of an
				// encoding collision — indistinguishable, so it must error,
				// never be counted or silently skipped.
				optOutLabel + ".true": "true|gpu-a",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "collision remnant cannot vacuously pass the negated predicate",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				// Codex repro: real key mixed (true on gpu-a, false on gpu-b)
				// while a distinct label "<key>.true"=other overwrote the
				// genuine "<key>.true" entry. The visible state is one
				// discarded value!=suffix entry plus a single remnant — the
				// remnant must fail closed, not be skipped (skipping would
				// pass !key while the key is on both GPU nodes).
				optOutLabel + ".true":  "other|system-a",
				optOutLabel + ".false": "false|gpu-b",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "malformed target reading without separator fails closed for the negated form",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "malformed target reading without separator fails closed for the positive form",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "empty node list fails closed",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "empty node member fails closed",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|gpu-a,,gpu-b",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "extra separator in target reading fails closed for the negated form",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				// Cut at the first pipe leaves node token "gpu-a|junk",
				// which can never equal a real universe member — decoding it
				// would vacuously pass the negated predicate.
				optOutLabel: "true|gpu-a|junk",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "whitespace node token fails closed for the negated form",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true| gpu-a",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "non-canonical node token fails closed for the positive form",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|GPU-A",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "malformed universe reading fails closed",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb",
				optOutLabel:                        "true|gpu-a",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "plain key present means prefixed entries are distinct labels",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "true|gpu-a",
				// encodeLabels never emits plain and disambiguated shapes for
				// one key, so this entry is a distinct label: gpu-b stays
				// unlabeled and the predicate fails.
				optOutLabel + ".true": "true|gpu-b",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:  "single dotted universe entry without the plain key is ambiguous",
			value: positive,
			labels: map[string]string{
				// No plain gke-accelerator reading and only one prefixed
				// entry — distinct label or collision remnant, so the
				// universe cannot be trusted; fail closed.
				"cloud.google.com/gke-accelerator.foo": "foo|node-a",
				optOutLabel:                            "true|node-a",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "hybrid encoding collision fails closed on overlapping node sets",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				// The real key is mixed (true on gpu-a, false on gpu-b) AND a
				// distinct label named "<key>.true" exists on both nodes.
				// encodeLabels writes both to the map key "<key>.true"; when
				// the distinct label wins, gpu-b appears under both "true"
				// and "false" — an impossible partition. Must error, never
				// pass (gpu-b genuinely carries key=false).
				optOutLabel + ".true":  "true|gpu-a,gpu-b",
				optOutLabel + ".false": "false|gpu-b",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "hybrid collision fails closed for the negated form too",
			value: negated,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel + ".true":              "true|gpu-a,gpu-b",
				optOutLabel + ".false":             "false|gpu-b",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:  "dotted label value through the disambiguated shape",
			value: optOutLabel + "=a.b",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				// Genuine disambiguation with dotted values: suffix equality
				// must compare the full remainder after the key prefix.
				optOutLabel + ".a.b": "a.b|gpu-a",
				optOutLabel + ".c.d": "c.d|gpu-b",
			},
			wantPassed: false,
			wantActual: "1 of 2 GPU node(s) do not match " + optOutLabel + "=a.b: gpu-b",
		},
		{
			name:  "truncated entry of a different dotted key is skipped, not an error",
			value: positive,
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a",
				optOutLabel:                        "true|gpu-a",
				// Shares the dotted prefix but is a different key (value !=
				// suffix); its truncation must not fail the evaluation
				// because the entry never participates.
				optOutLabel + ".mode": "on|gpu-a,gpu-b (+3 more)",
			},
			wantPassed: true,
		},
		{
			name:     "negated form with an illegal double-slash key is rejected",
			value:    "!invalid//label",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "positive form with an illegal key is rejected",
			value:    "invalid//label=true",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "scalar operator grammar is rejected",
			value:    ">= true",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "empty selector is rejected",
			value:    "",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "negated form with a value is rejected",
			value:    "!" + optOutLabel + "=true",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			// Valid key, invalid label value: IsLabelValue must be the sole
			// rejecting predicate (the key passes IsLabelKey).
			name:     "positive form with an invalid label value is rejected",
			value:    optOutLabel + "=bad value",
			labels:   map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			// Kubernetes permits empty label values and the collector
			// encodes them ("|<nodes>"), so "key=" is a valid positive
			// form: every GPU node must carry the key with an empty value.
			name:  "empty-value form passes when every GPU node carries the key with an empty value",
			value: optOutLabel + "=",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel:                        "|gpu-a,gpu-b",
			},
			wantPassed: true,
			wantActual: "all 2 GPU node(s)",
		},
		{
			// Mixed empty/non-empty values arrive disambiguated; the
			// empty-value entry's map key is "<key>." (suffix ""), which no
			// real label key can collide with (keys may not end in a dot).
			name:  "empty-value form fails on mixed values via disambiguated keys",
			value: optOutLabel + "=",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				optOutLabel + ".":                  "|gpu-a",
				optOutLabel + ".true":              "true|gpu-b",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: tt.value}
			snap := topologySnapshot(tt.labels)
			if tt.lossless {
				snap = losslessTopologySnapshotFor("gke", tt.labels)
			}
			result := Evaluate(c, snap)

			if tt.wantCode != "" {
				if result.Error == nil {
					t.Fatalf("expected error with code %s, got none (passed=%v, actual=%q)",
						tt.wantCode, result.Passed, result.Actual)
				}
				if errorstest.ReportedCode(result.Error) != tt.wantCode {
					t.Fatalf("error code = %v, want %s", result.Error, tt.wantCode)
				}
				if tt.wantMessage != "" && !strings.Contains(result.Error.Error(), tt.wantMessage) {
					t.Errorf("error message = %q, want substring %q", result.Error.Error(), tt.wantMessage)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("unexpected error: %v", result.Error)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v (actual=%q)", result.Passed, tt.wantPassed, result.Actual)
			}
			if tt.wantActual != "" && !strings.Contains(result.Actual, tt.wantActual) {
				t.Errorf("Actual = %q, want substring %q", result.Actual, tt.wantActual)
			}
		})
	}
}

// TestEvaluateGPUNodesLabelUnavailableReadings pins the fail-closed behavior
// when the snapshot carries no NodeTopology label subtype at all.
func TestEvaluateGPUNodesLabelUnavailableReadings(t *testing.T) {
	t.Parallel()

	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: optOutLabel + "=true"}
	for _, tt := range []struct {
		name string
		snap *snapshotter.Snapshot
	}{
		{"nil snapshot", nil},
		{"no NodeTopology measurement", evalSnapshot()},
		{"NodeTopology without label subtype", &snapshotter.Snapshot{
			Measurements: []*measurement.Measurement{
				{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{Name: "summary"}}},
			},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Evaluate(c, tt.snap)
			if result.Error == nil {
				t.Fatalf("expected error, got passed=%v actual=%q", result.Passed, result.Actual)
			}
			if errorstest.ReportedCode(result.Error) != errors.ErrCodeNotFound {
				t.Fatalf("error code = %v, want %s", result.Error, errors.ErrCodeNotFound)
			}
		})
	}
}

// TestEvaluateGPUNodesLabelPerService pins the per-service fail-closed shapes
// added by issue #2359. The universe label is resolved from the snapshot's
// k8s.node.provider (via fingerprint.FromMeasurements), so a snapshot with no
// resolvable provider or a service the table has no entry for must fail
// closed with a service-named diagnostic — never as "empty universe", which
// would masquerade as a snapshot problem.
//
// Kept separate from the main table so the "provider=gke" default there
// stays implicit rather than being repeated on every case.
func TestEvaluateGPUNodesLabelPerService(t *testing.T) {
	t.Parallel()

	// A well-formed GKE-shaped label subtype the provider variants share, so
	// each failure mode is provably reached BEFORE decoding — no case can
	// accidentally pass by tripping a decoder error first.
	gkeLabels := map[string]string{
		"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
		optOutLabel:                        "true|gpu-a,gpu-b",
	}

	tests := []struct {
		name        string
		value       string
		provider    string
		labels      map[string]string
		wantCode    errors.ErrorCode
		wantMessage string // substring match on the error message
	}{
		{
			name:        "unknown provider fails closed with a provider-shaped diagnostic",
			value:       optOutLabel + "=true",
			provider:    "",
			labels:      gkeLabels,
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: "no resolvable k8s.node.provider",
		},
		{
			name:        "unknown provider on the negated form also fails closed",
			value:       "!" + optOutLabel,
			provider:    "",
			labels:      gkeLabels,
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: "no resolvable k8s.node.provider",
		},
		{
			name:        "service without a declared universe label fails closed naming the service (eks)",
			value:       optOutLabel + "=true",
			provider:    "eks",
			labels:      gkeLabels,
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: `service "eks"`,
		},
		{
			name:        "service without a declared universe label also fails the negated form (aks)",
			value:       "!" + optOutLabel,
			provider:    "aks",
			labels:      gkeLabels,
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: `service "aks"`,
		},
		{
			name:        "OKE also fails closed until a profile declares its label",
			value:       optOutLabel + "=true",
			provider:    "oke",
			labels:      gkeLabels,
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: `service "oke"`,
		},
		{
			name:     "declared service with the universe label absent from every node keeps the empty-universe diagnostic",
			value:    optOutLabel + "=true",
			provider: "gke",
			// gke-accelerator absent; only the opt-out label is present, so the
			// GPU universe is empty despite the service having a mapping.
			labels: map[string]string{
				optOutLabel: "true|node-a",
			},
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: "GPU-node universe is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: tt.value}
			result := Evaluate(c, topologySnapshotFor(tt.provider, tt.labels))

			if result.Error == nil {
				t.Fatalf("expected error, got passed=%v actual=%q", result.Passed, result.Actual)
			}
			if errorstest.ReportedCode(result.Error) != tt.wantCode {
				t.Fatalf("error code = %v, want %s", result.Error, tt.wantCode)
			}
			if !strings.Contains(result.Error.Error(), tt.wantMessage) {
				t.Errorf("error message = %q, want substring %q", result.Error.Error(), tt.wantMessage)
			}
		})
	}
}

// TestEvaluateReadinessGPUNodesLabelUniverse tests which GPU-node universe
// EvaluateReadiness uses for mapped, unmapped, and unresolvable services.
func TestEvaluateReadinessGPUNodesLabelUniverse(t *testing.T) {
	t.Parallel()

	const (
		present  = "nvidia.com/gpu.present"
		mofedSet = mofed + "=false"
	)

	tests := []struct {
		name        string
		value       string
		provider    string
		labels      map[string]string
		lossless    bool // encode labels as items instead of legacy Data
		wantPassed  bool
		wantCode    errors.ErrorCode // "" means no error expected
		wantActual  string           // substring match, "" skips the check
		wantMessage string           // substring match on the error message, "" skips the check
	}{
		{
			name:     "unknown service passes when every GPU node carries the label",
			value:    mofedSet,
			provider: "",
			labels: map[string]string{
				present: "true|gpu-a,gpu-b",
				mofed:   "false|gpu-a,gpu-b,cpu-a",
			},
			wantPassed: true,
			wantActual: "all 2 GPU node(s)",
		},
		{
			name:     "unmapped service fails naming the GPU node still waiting",
			value:    mofedSet,
			provider: "eks",
			labels: map[string]string{
				present:          "true|gpu-a,gpu-b",
				mofed + ".false": "false|gpu-a",
				mofed + ".true":  "true|gpu-b",
			},
			wantPassed: false,
			wantActual: "1 of 2 GPU node(s) do not match " + mofedSet + ": gpu-b",
		},
		{
			name:     "unmapped service fails when a GPU node lacks the label",
			value:    mofedSet,
			provider: "oke",
			labels: map[string]string{
				present: "true|gpu-a,gpu-b",
				mofed:   "false|gpu-a",
			},
			wantPassed: false,
			wantActual: "gpu-b",
		},
		{
			name:     "negated form passes when no GPU node carries the key",
			value:    "!" + optOutLabel,
			provider: "",
			labels: map[string]string{
				present:     "true|gpu-a",
				optOutLabel: "true|cpu-a",
			},
			lossless:   true,
			wantPassed: true,
			wantActual: "all 1 GPU node(s) match !" + optOutLabel,
		},
		{
			name:     "nodes labeled gpu.present=false are outside the universe",
			value:    mofedSet,
			provider: "",
			labels: map[string]string{
				present + ".true":  "true|gpu-a",
				present + ".false": "false|cpu-a",
				mofed:              "false|gpu-a",
			},
			wantPassed: true,
			wantActual: "all 1 GPU node(s)",
		},
		{
			name:     "no gpu.present label fails closed and points at deployment",
			value:    mofedSet,
			provider: "",
			labels: map[string]string{
				mofed: "false|gpu-a",
			},
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: "capture the snapshot after the bundle is deployed",
		},
		{
			name:     "only gpu.present=false fails closed as an empty universe",
			value:    "!" + optOutLabel,
			provider: "eks",
			labels: map[string]string{
				present: "false|cpu-a",
			},
			wantCode:    errors.ErrCodeNotFound,
			wantMessage: "GPU-node universe is empty",
		},
		{
			name:     "truncated gpu.present reading fails closed",
			value:    mofedSet,
			provider: "",
			labels: map[string]string{
				present: "true|gpu-a (+3 more)",
				mofed:   "false|gpu-a",
			},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			// gpu-b carries gke-accelerator but not gpu.present, so only
			// GKE's own universe counts it as a GPU node.
			name:     "mapped service keeps its universe label",
			value:    optOutLabel + "=true",
			provider: "gke",
			labels: map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb|gpu-a,gpu-b",
				present:                            "true|gpu-a",
				optOutLabel:                        "true|gpu-a",
			},
			wantPassed: false,
			wantActual: "1 of 2 GPU node(s) do not match " + optOutLabel + "=true: gpu-b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: tt.value}
			snap := topologySnapshotFor(tt.provider, tt.labels)
			if tt.lossless {
				snap = losslessTopologySnapshotFor(tt.provider, tt.labels)
			}
			result := EvaluateReadiness(c, snap)

			if tt.wantCode != "" {
				if result.Error == nil {
					t.Fatalf("expected error with code %s, got none (passed=%v, actual=%q)",
						tt.wantCode, result.Passed, result.Actual)
				}
				if errorstest.ReportedCode(result.Error) != tt.wantCode {
					t.Fatalf("error code = %v, want %s", result.Error, tt.wantCode)
				}
				if tt.wantMessage != "" && !strings.Contains(result.Error.Error(), tt.wantMessage) {
					t.Errorf("error message = %q, want substring %q", result.Error.Error(), tt.wantMessage)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("unexpected error: %v", result.Error)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v (actual=%q)", result.Passed, tt.wantPassed, result.Actual)
			}
			if tt.wantActual != "" && !strings.Contains(result.Actual, tt.wantActual) {
				t.Errorf("Actual = %q, want substring %q", result.Actual, tt.wantActual)
			}
		})
	}
}

// TestGPUNodesLabelUniverseFallbackIsReadinessOnly tests that Evaluate fails
// closed on snapshots that EvaluateReadiness evaluates.
func TestGPUNodesLabelUniverseFallbackIsReadinessOnly(t *testing.T) {
	t.Parallel()

	labels := map[string]string{
		"nvidia.com/gpu.present": "true|gpu-a,gpu-b",
		optOutLabel:              "true|gpu-a,gpu-b",
	}
	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: optOutLabel + "=true"}

	for _, provider := range []string{"", "eks", "aks"} {
		t.Run("provider="+provider, func(t *testing.T) {
			t.Parallel()
			snap := topologySnapshotFor(provider, labels)

			gen := Evaluate(c, snap)
			if gen.Error == nil {
				t.Fatalf("Evaluate: expected fail-closed error, got passed=%v actual=%q", gen.Passed, gen.Actual)
			}
			if errorstest.ReportedCode(gen.Error) != errors.ErrCodeNotFound {
				t.Fatalf("Evaluate error code = %v, want %s", gen.Error, errors.ErrCodeNotFound)
			}
			if !strings.Contains(gen.Error.Error(), "validation.readiness.constraints") {
				t.Errorf("Evaluate error = %q, want it to point at validation.readiness.constraints", gen.Error.Error())
			}

			ready := EvaluateReadiness(c, snap)
			if ready.Error != nil {
				t.Fatalf("EvaluateReadiness: unexpected error: %v", ready.Error)
			}
			if !ready.Passed {
				t.Errorf("EvaluateReadiness: Passed = false, want true (actual=%q)", ready.Actual)
			}
		})
	}
}

// TestEvaluateReadinessGPUNodesLabelRoundTripsCollectorEncoding tests
// EvaluateReadiness on topology.Collector output for nodes with mixed
// gpu.present values, which the collector reports as one reading per value.
func TestEvaluateReadinessGPUNodesLabelRoundTripsCollectorEncoding(t *testing.T) {
	t.Parallel()

	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	c := &topology.Collector{
		ClientSet: fake.NewClientset(
			node("gpu-a", map[string]string{"nvidia.com/gpu.present": "true", mofed: "false"}),
			node("gpu-b", map[string]string{"nvidia.com/gpu.present": "true", mofed: "true"}),
			node("cpu-a", map[string]string{"nvidia.com/gpu.present": "false", mofed: "true"}),
		),
	}
	m, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() failed: %v", err)
	}
	snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{providerMeasurement(""), m}}

	result := EvaluateReadiness(recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: mofed + "=false"}, snap)
	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}
	if result.Passed {
		t.Fatal("Passed = true, want false: gpu-b still waits for MOFED")
	}
	if want := "1 of 2 GPU node(s) do not match " + mofed + "=false: gpu-b"; !strings.Contains(result.Actual, want) {
		t.Errorf("Actual = %q, want substring %q", result.Actual, want)
	}
}

// TestSummarizeNodesCapsList pins the failure-message cap so a large cluster
// does not dump hundreds of node names into a diagnostic — including the
// exact-cap boundary, where no "(+N more)" suffix may appear.
func TestSummarizeNodesCapsList(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		nodes []string
		want  string
	}{
		{"over cap", []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7"}, "n1,n2,n3,n4,n5 (+2 more)"},
		{"one over cap", []string{"n1", "n2", "n3", "n4", "n5", "n6"}, "n1,n2,n3,n4,n5 (+1 more)"},
		{"exactly at cap", []string{"n1", "n2", "n3", "n4", "n5"}, "n1,n2,n3,n4,n5"},
		{"single node", []string{"n1"}, "n1"},
		{"nil input", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := summarizeNodes(tt.nodes); got != tt.want {
				t.Errorf("summarizeNodes(%v) = %q, want %q", tt.nodes, got, tt.want)
			}
		})
	}
}

// TestGPUNodesLabelRoundTripsCollectorEncoding pins the cross-package wire
// format: real topology.Collector output (not hand-built strings) must
// decode and evaluate correctly, so a collector-side format change — a
// separator swap, a different disambiguation trigger — cannot silently
// break the decoder or fail it closed on healthy snapshots. Covers the
// plain, disambiguated, and truncated encoded shapes. The lossless-encoding
// rework (#2003) is the durable resolution; until then this test is the
// contract.
func TestGPUNodesLabelRoundTripsCollectorEncoding(t *testing.T) {
	t.Parallel()

	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	gpuLabels := func(optOut string) map[string]string {
		l := map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb"}
		if optOut != "" {
			l[optOutLabel] = optOut
		}
		return l
	}
	collect := func(t *testing.T, maxNodes int, nodes ...*corev1.Node) *snapshotter.Snapshot {
		t.Helper()
		objects := make([]runtime.Object, len(nodes))
		for i, n := range nodes {
			objects[i] = n
		}
		c := &topology.Collector{
			ClientSet:        fake.NewClientset(objects...),
			MaxNodesPerEntry: maxNodes,
		}
		m, err := c.Collect(context.Background())
		if err != nil {
			t.Fatalf("Collect() failed: %v", err)
		}
		return &snapshotter.Snapshot{Measurements: []*measurement.Measurement{
			providerMeasurement("gke"), m,
		}}
	}
	eval := func(snap *snapshotter.Snapshot, value string) EvalResult {
		return Evaluate(recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: value}, snap)
	}

	t.Run("plain shape: uniform value passes the positive form", func(t *testing.T) {
		t.Parallel()
		snap := collect(t, 0,
			node("gpu-a", gpuLabels("true")),
			node("gpu-b", gpuLabels("true")))
		result := eval(snap, optOutLabel+"=true")
		if result.Error != nil {
			t.Fatalf("unexpected error: %v", result.Error)
		}
		if !result.Passed {
			t.Errorf("Passed = false, want true (actual=%q)", result.Actual)
		}
	})

	t.Run("disambiguated shape: mixed values fail the positive form with the offender named", func(t *testing.T) {
		t.Parallel()
		snap := collect(t, 0,
			node("gpu-a", gpuLabels("true")),
			node("gpu-b", gpuLabels("false")))
		result := eval(snap, optOutLabel+"=true")
		if result.Error != nil {
			t.Fatalf("unexpected error: %v", result.Error)
		}
		if result.Passed {
			t.Error("Passed = true, want false: gpu-b carries value false")
		}
		if !strings.Contains(result.Actual, "gpu-b") {
			t.Errorf("Actual = %q, want it to name gpu-b", result.Actual)
		}
	})

	t.Run("disambiguated shape: label absent everywhere passes the negated form", func(t *testing.T) {
		t.Parallel()
		snap := collect(t, 0,
			node("gpu-a", gpuLabels("")),
			node("gpu-b", gpuLabels("")))
		result := eval(snap, "!"+optOutLabel)
		if result.Error != nil {
			t.Fatalf("unexpected error: %v", result.Error)
		}
		if !result.Passed {
			t.Errorf("Passed = false, want true (actual=%q)", result.Actual)
		}
	})

	t.Run("empty-value shape: uniform empty value passes the empty-value form", func(t *testing.T) {
		t.Parallel()
		withEmpty := func(name string) *corev1.Node {
			return node(name, map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb",
				optOutLabel:                        "",
			})
		}
		snap := collect(t, 0, withEmpty("gpu-a"), withEmpty("gpu-b"))
		result := eval(snap, optOutLabel+"=")
		if result.Error != nil {
			t.Fatalf("unexpected error: %v", result.Error)
		}
		if !result.Passed {
			t.Errorf("Passed = false, want true (actual=%q)", result.Actual)
		}
		// The same snapshot must fail the "=true" form: an empty value is
		// not "true".
		result = eval(snap, optOutLabel+"=true")
		if result.Error != nil {
			t.Fatalf("unexpected error: %v", result.Error)
		}
		if result.Passed {
			t.Error("Passed = true for =true against empty-valued labels, want false")
		}
	})

	t.Run("group-encoded truncated shape decides accurately and pre-group fails closed", func(t *testing.T) {
		t.Parallel()
		snap := collect(t, 1, // 2 nodes, cap 1 -> "(+1 more)" tail on legacy data, exact groups in group subtype
			node("gpu-a", gpuLabels("true")),
			node("gpu-b", gpuLabels("true")))

		// With node groups present, evaluation succeeds accurately despite capped data lists.
		pos := eval(snap, optOutLabel+"=true")
		if pos.Error != nil || !pos.Passed {
			t.Errorf("eval(%q) with groups: passed=%v err=%v, want passed=true err=nil",
				optOutLabel+"=true", pos.Passed, pos.Error)
		}
		neg := eval(snap, "!"+optOutLabel)
		if neg.Error != nil || neg.Passed {
			t.Errorf("eval(%q) with groups: passed=%v err=%v, want passed=false err=nil",
				"!"+optOutLabel, neg.Passed, neg.Error)
		}

		// Stripping the group subtype simulates a pre-group snapshot: truncated lists still fail closed.
		for _, m := range snap.Measurements {
			if m.Type == measurement.TypeNodeTopology {
				filtered := m.Subtypes[:0]
				for _, st := range m.Subtypes {
					if st.Name != "group" {
						filtered = append(filtered, st)
					}
				}
				m.Subtypes = filtered
			}
		}
		for _, value := range []string{optOutLabel + "=true", "!" + optOutLabel} {
			result := eval(snap, value)
			if result.Error == nil {
				t.Errorf("eval(%q) on pre-group truncated readings: error = nil, want fail-closed (passed=%v)",
					value, result.Passed)
				continue
			}
			if errorstest.ReportedCode(result.Error) != errors.ErrCodeInvalidRequest {
				t.Errorf("eval(%q) error code = %v, want %s", value, result.Error, errors.ErrCodeInvalidRequest)
			}
			// Items path: the truncated item must name the recapture remedy.
			if !strings.Contains(result.Error.Error(), recaptureRemedy) {
				t.Errorf("eval(%q) error message = %q, want substring %q", value, result.Error.Error(), recaptureRemedy)
			}
		}
	})

	t.Run("collapsed key fails closed for both positive and negated selectors", func(t *testing.T) {
		t.Parallel()
		const count = 65
		nodes := make([]*corev1.Node, 0, count)
		for i := range count {
			lbls := gpuLabels("true")
			lbls["custom/high-card"] = fmt.Sprintf("val-%03d", i)
			nodes = append(nodes, node(fmt.Sprintf("gpu-%03d", i), lbls))
		}
		snap := collect(t, 0, nodes...)
		for _, sel := range []string{"custom/high-card=val-001", "!custom/high-card"} {
			result := eval(snap, sel)
			if result.Error == nil {
				t.Errorf("eval(%q) on collapsed key: error = nil, want fail-closed (passed=%v)", sel, result.Passed)
				continue
			}
			if errorstest.ReportedCode(result.Error) != errors.ErrCodeInvalidRequest {
				t.Errorf("eval(%q) error code = %v, want %s", sel, result.Error, errors.ErrCodeInvalidRequest)
			}
			if !strings.Contains(result.Error.Error(), "collapsed") {
				t.Errorf("eval(%q) error %q should mention collapsed", sel, result.Error.Error())
			}
		}
	})

	t.Run("large 300-node cluster evaluates accurately from groups", func(t *testing.T) {
		t.Parallel()
		nodes := make([]*corev1.Node, 0, 300)
		for i := range 300 {
			val := "true"
			if i >= 295 {
				val = "false"
			}
			lbls := gpuLabels(val)
			lbls["kubernetes.io/hostname"] = fmt.Sprintf("gpu-%04d", i)
			nodes = append(nodes, node(fmt.Sprintf("gpu-%04d", i), lbls))
		}
		snap := collect(t, 0, nodes...)
		result := eval(snap, optOutLabel+"=true")
		if result.Error != nil {
			t.Fatalf("unexpected error on 300-node cluster: %v", result.Error)
		}
		if result.Passed {
			t.Fatalf("Passed = true when 5 of 300 GPU nodes have %s=false", optOutLabel)
		}
		if !strings.Contains(result.Actual, "5 of 300 GPU node(s)") {
			t.Errorf("Actual = %q, want 5 of 300 GPU node(s)", result.Actual)
		}
	})
}

// TestGPUNodesLabelLosslessEncodingResolvesCollision pins the #2003 fix at the
// evaluator boundary.
//
// The cluster carries two distinct labels whose folded map keys collide: the
// opt-out label with two values across the nodes (which encodeLabels
// disambiguates to "<key>.true" and "<key>.false"), and a separate label
// literally named "<key>.true". In the folded encoding one reading silently
// overwrites the other by map iteration order, so the same snapshot evaluated
// twice can disagree. The item encoding keeps key and value apart, so the
// target label's readings are recovered exactly and the verdict is stable.
//
// Repeated because the failure it guards against is a race on map ordering: a
// single run can pass by luck.
func TestGPUNodesLabelLosslessEncodingResolvesCollision(t *testing.T) {
	t.Parallel()

	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	gpuLabels := func(optOut string) map[string]string {
		return map[string]string{
			"cloud.google.com/gke-accelerator": "nvidia-h100-80gb",
			optOutLabel:                        optOut,
			// A distinct label whose name equals the disambiguated form of
			// optOutLabel + ".true" — the collision.
			optOutLabel + ".true": "true",
		}
	}

	const runs = 50
	verdicts := make(map[string]int)
	for range runs {
		c := &topology.Collector{
			ClientSet: fake.NewClientset(
				node("gpu-a", gpuLabels("true")),
				node("gpu-b", gpuLabels("false")),
			),
		}
		m, err := c.Collect(context.Background())
		if err != nil {
			t.Fatalf("Collect() failed: %v", err)
		}
		snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{
			providerMeasurement("gke"), m,
		}}

		// gpu-b carries "false", so "=true" must fail — deterministically,
		// and for the right reason rather than by a lost reading.
		result := Evaluate(recipe.Constraint{
			Name:  GPUNodesLabelConstraintName,
			Value: optOutLabel + "=true",
		}, snap)

		switch {
		case result.Error != nil:
			verdicts["error"]++
		case result.Passed:
			verdicts["passed"]++
		default:
			verdicts["failed"]++
		}
	}

	if len(verdicts) != 1 {
		t.Fatalf("verdict is not deterministic across %d runs: %v — the collision is still "+
			"reaching the evaluator", runs, verdicts)
	}
	if verdicts["failed"] != runs {
		t.Errorf("verdicts = %v, want all %d runs to report failed (gpu-b carries %q=false)",
			verdicts, runs, optOutLabel)
	}
}

// TestGPUNodesLabelLegacyDataSnapshotStillEvaluates pins backward
// compatibility: a snapshot captured before the item encoding carries only the
// folded Data map, and must keep evaluating exactly as it did. Without this
// the Data fallback could rot unnoticed, since every other test now exercises
// the item path via the real collector.
func TestGPUNodesLabelLegacyDataSnapshotStillEvaluates(t *testing.T) {
	t.Parallel()

	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	c := &topology.Collector{
		ClientSet: fake.NewClientset(
			node("gpu-a", map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb",
				optOutLabel:                        "true",
			}),
			node("gpu-b", map[string]string{
				"cloud.google.com/gke-accelerator": "nvidia-h100-80gb",
				optOutLabel:                        "true",
			}),
		),
	}
	m, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() failed: %v", err)
	}

	// Strip Items, leaving the shape an older aicr wrote.
	for i := range m.Subtypes {
		m.Subtypes[i].Items = nil
	}
	snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{
		providerMeasurement("gke"), m,
	}}

	result := Evaluate(recipe.Constraint{
		Name:  GPUNodesLabelConstraintName,
		Value: optOutLabel + "=true",
	}, snap)
	if result.Error != nil {
		t.Fatalf("legacy Data-only snapshot: unexpected error: %v", result.Error)
	}
	if !result.Passed {
		t.Errorf("legacy Data-only snapshot: Passed = false, want true (actual=%q)", result.Actual)
	}
}

// labelItem is one hand-written label reading. The real collector aggregates
// through map[labelID][]string and so can never place a node under two values
// of one key; forging the item list is the only way to reach the guard.
type labelItem struct{ key, value, nodes string }

func itemsSnapshot(items ...labelItem) *snapshotter.Snapshot {
	return itemsSnapshotFor("gke", items...)
}

func itemsSnapshotFor(provider string, items ...labelItem) *snapshotter.Snapshot {
	entries := make([]measurement.ItemEntry, 0, len(items))
	for _, it := range items {
		names := strings.Split(it.nodes, ",")
		entries = append(entries, measurement.ItemEntry{
			Context: map[string]string{"key": it.key, "value": it.value},
			Data: map[string]measurement.Reading{
				"node-count": measurement.Int(len(names)),
				"node-list":  measurement.Str(it.nodes),
				"truncated":  measurement.Bool(false),
			},
		})
	}
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			providerMeasurement(provider),
			{
				Type:     measurement.TypeNodeTopology,
				Subtypes: []measurement.Subtype{{Name: "label", Items: entries}},
			},
		},
	}
}

// TestGPUNodesLabelRejectsNonPartitionedItems tests that evaluation fails
// closed when one node is listed under two values of the same label key.
func TestGPUNodesLabelRejectsNonPartitionedItems(t *testing.T) {
	t.Parallel()

	const accel = "cloud.google.com/gke-accelerator"
	universe := []labelItem{{accel, "nvidia-h100-80gb", "gpu-a,gpu-b"}}

	tests := []struct {
		name    string
		items   []labelItem
		wantErr bool
		// Checked only when wantErr is false.
		wantPassed bool
	}{
		{
			name:    "node under two values of the target key",
			items:   append(universe, labelItem{optOutLabel, "true", "gpu-a,gpu-b"}, labelItem{optOutLabel, "false", "gpu-a"}),
			wantErr: true,
		},
		{
			// Order must not matter: the contradiction is the same fact.
			name:    "node under two values, contradicting entry first",
			items:   append(universe, labelItem{optOutLabel, "false", "gpu-a"}, labelItem{optOutLabel, "true", "gpu-a,gpu-b"}),
			wantErr: true,
		},
		{
			// The guard also covers the universe key, which is decoded by the
			// same function before the target key is read.
			name: "node under two values of the universe key",
			items: []labelItem{
				{accel, "nvidia-h100-80gb", "gpu-a"},
				{accel, "nvidia-a100-80gb", "gpu-a"},
				{optOutLabel, "true", "gpu-a"},
			},
			wantErr: true,
		},
		{
			// Redundant, not contradictory — and the folded encoding accepts
			// it, so rejecting here would split the two paths.
			name:       "node repeated under the same value",
			items:      append(universe, labelItem{optOutLabel, "true", "gpu-a,gpu-b"}, labelItem{optOutLabel, "true", "gpu-a"}),
			wantErr:    false,
			wantPassed: true,
		},
		{
			name:       "node repeated within a single entry",
			items:      append(universe, labelItem{optOutLabel, "true", "gpu-a,gpu-a,gpu-b"}),
			wantErr:    false,
			wantPassed: true,
		},
		{
			// The guard must not turn an honest disagreement into an error:
			// disjoint node sets are a real cluster that simply fails.
			name:       "honest mixed cluster still fails rather than errors",
			items:      append(universe, labelItem{optOutLabel, "true", "gpu-a"}, labelItem{optOutLabel, "false", "gpu-b"}),
			wantErr:    false,
			wantPassed: false,
		},
	}

	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: optOutLabel + "=true"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Evaluate(c, itemsSnapshot(tt.items...))

			if !tt.wantErr {
				if result.Error != nil {
					t.Fatalf("unexpected error: %v", result.Error)
				}
				if result.Passed != tt.wantPassed {
					t.Errorf("passed = %v, want %v (actual: %q)", result.Passed, tt.wantPassed, result.Actual)
				}
				return
			}
			if result.Error == nil {
				t.Fatalf("expected an error, got passed=%v actual=%q", result.Passed, result.Actual)
			}
			if errorstest.ReportedCode(result.Error) != errors.ErrCodeInvalidRequest {
				t.Errorf("error code = %v, want %s", result.Error, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

// rawItemsSnapshot builds a label subtype from items given verbatim, so a test
// can express shapes itemsSnapshot's well-formed builder cannot.
func rawItemsSnapshot(items ...measurement.ItemEntry) *snapshotter.Snapshot {
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			providerMeasurement("gke"),
			{
				Type:     measurement.TypeNodeTopology,
				Subtypes: []measurement.Subtype{{Name: "label", Items: items}},
			},
		},
	}
}

// TestGPUNodesLabelItemsFailClosed pins the two rejection paths on the item
// side. Both must surface as an evaluation error rather than a verdict: a
// snapshot the decoder cannot read is not evidence that the cluster is ready.
func TestGPUNodesLabelItemsFailClosed(t *testing.T) {
	t.Parallel()

	const accel = "cloud.google.com/gke-accelerator"
	wellFormed := func(key, value, nodes string) measurement.ItemEntry {
		return measurement.ItemEntry{
			Context: map[string]string{"key": key, "value": value},
			Data: map[string]measurement.Reading{
				"node-count": measurement.Int(len(strings.Split(nodes, ","))),
				"node-list":  measurement.Str(nodes),
				"truncated":  measurement.Bool(false),
			},
		}
	}

	tests := []struct {
		name  string
		items []measurement.ItemEntry
	}{
		{
			// A structurally broken item fails the shared accessor, and the
			// constraint must wrap rather than treat it as "no readings".
			name: "item rejected by the decoder",
			items: []measurement.ItemEntry{{
				Context: map[string]string{"key": accel, "value": "nvidia-h100-80gb"},
				Data:    map[string]measurement.Reading{"node-list": measurement.Str("gpu-a")},
			}},
		},
		{
			// Structurally valid, but the node token is not a node name. A
			// name that can never equal a universe member would make the
			// negated predicate pass vacuously.
			name: "node token is not a canonical node name",
			items: []measurement.ItemEntry{
				wellFormed(accel, "nvidia-h100-80gb", "gpu-a"),
				wellFormed(optOutLabel, "true", "gpu a"),
			},
		},
	}

	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: optOutLabel + "=true"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Evaluate(c, rawItemsSnapshot(tt.items...))
			if result.Error == nil {
				t.Fatalf("expected an error, got passed=%v actual=%q", result.Passed, result.Actual)
			}
			if errorstest.ReportedCode(result.Error) != errors.ErrCodeInvalidRequest {
				t.Errorf("error code = %v, want %s", result.Error, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestEvaluateGPUNodesLabel_GroupFailClosedCases(t *testing.T) {
	t.Parallel()

	snapWith := func(provider string, labelItems, groupItems []measurement.ItemEntry) *snapshotter.Snapshot {
		var ms []*measurement.Measurement
		if provider != "" {
			ms = append(ms, &measurement.Measurement{
				Type: measurement.TypeK8s,
				Subtypes: []measurement.Subtype{{
					Name: "node",
					Data: map[string]measurement.Reading{"provider": measurement.Str(provider)},
				}},
			})
		}
		ms = append(ms, &measurement.Measurement{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{
				{Name: "label", Items: labelItems},
				{Name: "group", Items: groupItems},
			},
		})
		return &snapshotter.Snapshot{Measurements: ms}
	}

	groupItem := func(id string, count int, samples string) measurement.ItemEntry {
		return measurement.ItemEntry{
			Context: map[string]string{"id": id},
			Data: map[string]measurement.Reading{
				"node-count":   measurement.Int(count),
				"sample-nodes": measurement.Str(samples),
			},
		}
	}

	labelItemWithGroups := func(key, val string, count int, nodes string, groups string) measurement.ItemEntry {
		d := map[string]measurement.Reading{
			"node-count": measurement.Int(count),
			"node-list":  measurement.Str(nodes),
			"truncated":  measurement.Bool(false),
		}
		if groups != "" {
			d["groups"] = measurement.Str(groups)
		}
		return measurement.ItemEntry{
			Context: map[string]string{"key": key, "value": val},
			Data:    d,
		}
	}

	const accel = "cloud.google.com/gke-accelerator"
	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: "nvidia.com/gpu.product=NVIDIA-H100"}

	t.Run("empty GPU universe on group-encoded snapshot", func(t *testing.T) {
		t.Parallel()
		snapGKE := snapWith("gke",
			[]measurement.ItemEntry{labelItemWithGroups("kubernetes.io/os", "linux", 2, "cpu-1,cpu-2", "g-cpu")},
			[]measurement.ItemEntry{groupItem("g-cpu", 2, "cpu-1,cpu-2")},
		)
		res := Evaluate(c, snapGKE)
		errorstest.WantError(t, res.Error, errors.ErrCodeNotFound, "GPU-node universe is empty")

		snapGeneric := snapWith("",
			[]measurement.ItemEntry{labelItemWithGroups("kubernetes.io/os", "linux", 2, "cpu-1,cpu-2", "g-cpu")},
			[]measurement.ItemEntry{groupItem("g-cpu", 2, "cpu-1,cpu-2")},
		)
		resReady := EvaluateReadiness(c, snapGeneric)
		errorstest.WantError(t, resReady.Error, errors.ErrCodeNotFound, "GPU Operator sets this label")
	})

	t.Run("reading with no group IDs in group-encoded snapshot", func(t *testing.T) {
		t.Parallel()
		snap := snapWith("gke",
			[]measurement.ItemEntry{labelItemWithGroups(accel, "nvidia-h100-80gb", 1, "gpu-1", "")},
			[]measurement.ItemEntry{groupItem("g-1", 1, "gpu-1")},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "carries no group IDs")
	})

	t.Run("reading references unknown group ID", func(t *testing.T) {
		t.Parallel()
		snap := snapWith("gke",
			[]measurement.ItemEntry{labelItemWithGroups(accel, "nvidia-h100-80gb", 1, "gpu-1", "g-missing")},
			[]measurement.ItemEntry{groupItem("g-1", 1, "gpu-1")},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "unknown group")
	})

	t.Run("group appears under two conflicting values for same key", func(t *testing.T) {
		t.Parallel()
		snap := snapWith("gke",
			[]measurement.ItemEntry{
				labelItemWithGroups(accel, "nvidia-h100-80gb", 1, "gpu-1", "g-1"),
				labelItemWithGroups("nvidia.com/gpu.product", "NVIDIA-H100", 1, "gpu-1", "g-1"),
				labelItemWithGroups("nvidia.com/gpu.product", "NVIDIA-B200", 1, "gpu-1", "g-1"),
			},
			[]measurement.ItemEntry{groupItem("g-1", 1, "gpu-1")},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "inconsistent")
	})

	t.Run("referenced groups node counts do not sum to reading node-count", func(t *testing.T) {
		t.Parallel()
		snap := snapWith("gke",
			[]measurement.ItemEntry{
				labelItemWithGroups(accel, "nvidia-h100-80gb", 2, "gpu-1,gpu-2", "g-1"),
				labelItemWithGroups("nvidia.com/gpu.product", "NVIDIA-H100", 2, "gpu-1,gpu-2", "g-1"),
			},
			[]measurement.ItemEntry{groupItem("g-1", 1, "gpu-1")},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "referenced groups cover 1 nodes")
	})

	t.Run("group with malformed sample node names", func(t *testing.T) {
		t.Parallel()
		snap := snapWith("gke",
			[]measurement.ItemEntry{labelItemWithGroups(accel, "nvidia-h100-80gb", 1, "gpu-1", "g-1")},
			[]measurement.ItemEntry{groupItem("g-1", 1, "bad node name")},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "malformed sample node names")
	})

	t.Run("legacy non-group path rejects collapsed label key", func(t *testing.T) {
		t.Parallel()
		snap := rawItemsSnapshot(
			measurement.ItemEntry{
				Context: map[string]string{"key": accel, "value": "nvidia-h100-80gb"},
				Data: map[string]measurement.Reading{
					"node-count": measurement.Int(1),
					"node-list":  measurement.Str("gpu-1"),
					"truncated":  measurement.Bool(false),
				},
			},
			measurement.ItemEntry{
				Context: map[string]string{"key": "nvidia.com/gpu.product"},
				Data: map[string]measurement.Reading{
					"collapsed":           measurement.Bool(true),
					"node-count":          measurement.Int(100),
					"distinct-values":     measurement.Int(70),
					"min-nodes-per-value": measurement.Int(1),
					"max-nodes-per-value": measurement.Int(2),
				},
			},
		)
		res := Evaluate(c, snap)
		errorstest.WantError(t, res.Error, errors.ErrCodeInvalidRequest, "collapsed")
	})
}

// TestEvaluateGPUNodesLabel_DuplicateGroupIDCountedOnce pins that a reading
// listing the same group ID twice counts that group's nodes once. Counting it
// twice would make the group sum disagree with the reading's node-count and
// reject a snapshot whose membership is otherwise consistent.
func TestEvaluateGPUNodesLabel_DuplicateGroupIDCountedOnce(t *testing.T) {
	t.Parallel()

	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	objects := []runtime.Object{
		node("gpu-a", map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb", optOutLabel: "true"}),
		node("gpu-b", map[string]string{"cloud.google.com/gke-accelerator": "nvidia-h100-80gb", optOutLabel: "true"}),
	}
	m, err := (&topology.Collector{ClientSet: fake.NewClientset(objects...)}).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() failed: %v", err)
	}
	snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{providerMeasurement("gke"), m}}
	c := recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: optOutLabel + "=true"}
	if res := Evaluate(c, snap); res.Error != nil || !res.Passed {
		t.Fatalf("baseline evaluation: passed=%v err=%v", res.Passed, res.Error)
	}

	duplicated := 0
	for i := range m.Subtypes {
		st := &m.Subtypes[i]
		if st.Name != "label" {
			continue
		}
		for j := range st.Items {
			if g, ok := st.Items[j].Data["groups"]; ok {
				st.Items[j].Data["groups"] = measurement.Str(g.String() + "," + strings.Split(g.String(), ",")[0])
				duplicated++
			}
		}
	}
	if duplicated == 0 {
		t.Fatal("collector output has no groups field to duplicate")
	}
	res := Evaluate(c, snap)
	if res.Error != nil {
		t.Fatalf("duplicate group ID rejected: %v", res.Error)
	}
	if !res.Passed {
		t.Errorf("Passed = false, want true (actual=%q)", res.Actual)
	}
}
