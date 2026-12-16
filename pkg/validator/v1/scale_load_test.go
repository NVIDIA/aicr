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

package v1

import (
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/validator/labels"
)

const (
	loadRunID = "run-2026-12-15-a"
	loadCheck = "scale-api-object-load"
)

func TestScaleLoadNamespaceShape(t *testing.T) {
	shape := regexp.MustCompile(`^aicr-scale-[0-9a-f]{8}-[0-9a-f]{4}(-[1-9][0-9]*)?$`)
	tests := []struct {
		name      string
		iteration int
		wantTail  string
	}{
		{"no iteration", 0, ""},
		{"a negative iteration is no iteration", -1, ""},
		{"first iteration", 1, "-1"},
		{"tenth iteration", 10, "-10"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScaleLoadNamespace(loadRunID, loadCheck, tt.iteration)
			if !shape.MatchString(got) {
				t.Fatalf("ScaleLoadNamespace() = %q, which is not the documented shape", got)
			}
			if len(got) > 63 {
				t.Errorf("ScaleLoadNamespace() = %q (%d chars), over the 63-character DNS label limit", got, len(got))
			}
			base := ScaleLoadNamespace(loadRunID, loadCheck, 0)
			if got != base+tt.wantTail {
				t.Errorf("ScaleLoadNamespace() = %q, want %q", got, base+tt.wantTail)
			}
		})
	}
}

// TestScaleLoadNamespaceIsDerivedFromRunAndCheck pins what the name must
// separate: two runs of one check, and two checks of one run, must not share
// a namespace, and a retry of the same pair must reclaim the same one.
func TestScaleLoadNamespaceIsDerivedFromRunAndCheck(t *testing.T) {
	base := ScaleLoadNamespace(loadRunID, loadCheck, 0)
	if again := ScaleLoadNamespace(loadRunID, loadCheck, 0); again != base {
		t.Errorf("the same run and check gave %q then %q", base, again)
	}
	if other := ScaleLoadNamespace("another-run", loadCheck, 0); other == base {
		t.Errorf("two runs of one check share the namespace %q", base)
	}
	if other := ScaleLoadNamespace(loadRunID, "another-check", 0); other == base {
		t.Errorf("two checks of one run share the namespace %q", base)
	}
}

// TestScaleCheckHashHandlesNamesALabelCannotHold is the reason the check is
// hashed at all: a name longer than a label value, or carrying characters a
// label value forbids, still yields a usable hash.
func TestScaleCheckHashHandlesNamesALabelCannotHold(t *testing.T) {
	for _, check := range []string{
		strings.Repeat("a", 200),
		"scale/api object load",
		"",
	} {
		got := ScaleCheckHash(check)
		if len(got) != ScaleCheckHashLen {
			t.Errorf("ScaleCheckHash(%q) = %q, want %d characters", check, got, ScaleCheckHashLen)
		}
		if !regexp.MustCompile(`^[0-9a-f]+$`).MatchString(got) {
			t.Errorf("ScaleCheckHash(%q) = %q, want lowercase hex", check, got)
		}
	}
}

// TestIsScaleLoadNamespace is the ownership predicate a destructive path
// depends on. Round-trips must hold, and everything else must fail closed.
func TestIsScaleLoadNamespace(t *testing.T) {
	owned := ScaleLoadNamespace(loadRunID, loadCheck, 0)
	tests := []struct {
		name  string
		ns    string
		runID string
		check string
		want  bool
	}{
		{"round trip", owned, loadRunID, loadCheck, true},
		{"round trip with an iteration", ScaleLoadNamespace(loadRunID, loadCheck, 7), loadRunID, loadCheck, true},
		{"another run", owned, "another-run", loadCheck, false},
		{"another check", owned, loadRunID, "another-check", false},
		{"empty run id", owned, "", loadCheck, false},
		{"empty check", owned, loadRunID, "", false},
		{"both empty", owned, "", "", false},
		{"another prefix", "aicr-nccl-perf-" + owned[len("aicr-scale-"):], loadRunID, loadCheck, false},
		{"the prefix alone", "aicr-scale-", loadRunID, loadCheck, false},
		{"prefix without the separator", "aicr-scaleXYZ", loadRunID, loadCheck, false},
		{"trailing text", owned + "x", loadRunID, loadCheck, false},
		{"zero iteration spelled out", owned + "-0", loadRunID, loadCheck, false},
		{"zero-padded iteration", owned + "-007", loadRunID, loadCheck, false},
		{"iteration with a sign", owned + "--1", loadRunID, loadCheck, false},
		{"an iteration past the label limit", owned + "-1" + strings.Repeat("0", ScaleMaxIterationDigits), loadRunID, loadCheck, false},
		{"an iteration no sane scenario reaches but the producer can emit", owned + "-1234567", loadRunID, loadCheck, true},
		{"two iterations", owned + "-1-2", loadRunID, loadCheck, false},
		{"uppercase", strings.ToUpper(owned), loadRunID, loadCheck, false},
		{"empty name", "", loadRunID, loadCheck, false},
		{"a user namespace that merely starts the same way", "aicr-scale-lab", loadRunID, loadCheck, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsScaleLoadNamespace(tt.ns, tt.runID, tt.check); got != tt.want {
				t.Errorf("IsScaleLoadNamespace(%q, %q, %q) = %v, want %v", tt.ns, tt.runID, tt.check, got, tt.want)
			}
		})
	}
}

// TestIsScaleLoadNamespaceForCheckHashRejectsAMalformedHash covers the sweep
// entry point, which reads the hash from a label a user could have written.
func TestIsScaleLoadNamespaceForCheckHashRejectsAMalformedHash(t *testing.T) {
	owned := ScaleLoadNamespace(loadRunID, loadCheck, 0)
	good := ScaleCheckHash(loadCheck)
	if !IsScaleLoadNamespaceForCheckHash(owned, loadRunID, good) {
		t.Fatalf("the derived name did not round-trip through its own hash %q", good)
	}
	for _, bad := range []string{"", good[:3], good + "0", strings.ToUpper(good), "zzzz", "    "} {
		if IsScaleLoadNamespaceForCheckHash(owned, loadRunID, bad) {
			t.Errorf("check hash %q was accepted for %q", bad, owned)
		}
	}
}

// TestScaleLoadNamespaceIsNotARunWorkloadNamespace keeps the two ownership
// predicates from overlapping: each cleanup path must claim only its own
// namespaces.
func TestScaleLoadNamespaceIsNotARunWorkloadNamespace(t *testing.T) {
	owned := ScaleLoadNamespace(loadRunID, loadCheck, 0)
	if IsRunWorkloadNamespace(owned, loadRunID) {
		t.Errorf("the performance predicate claims the scale load namespace %q", owned)
	}
	for _, perf := range []string{
		InferencePerfNamespace(WorkloadNamespaceSuffix(loadRunID)),
		NCCLPerfNamespace("default", WorkloadNamespaceSuffix(loadRunID)),
	} {
		if IsScaleLoadNamespace(perf, loadRunID, loadCheck) {
			t.Errorf("the scale predicate claims the performance namespace %q", perf)
		}
	}
}

func TestReportingPhasesCoverEveryPhaseThatWritesAReport(t *testing.T) {
	want := map[Phase]bool{PhaseDeployment: true, PhaseConformance: true, PhasePerformance: true, PhaseScale: true}
	if len(ReportingPhases) != len(want) {
		t.Fatalf("ReportingPhases = %v, want %d phases", ReportingPhases, len(want))
	}
	for _, p := range ReportingPhases {
		if !want[p] {
			t.Errorf("ReportingPhases lists unexpected phase %q", p)
		}
		delete(want, p)
	}
	for p := range want {
		t.Errorf("ReportingPhases omits %q, whose CTRF ConfigMap would leak", p)
	}
}

// TestScaleLoadNamespaceLabelsAreComplete pins the label set the sweeper's
// ownership predicate requires. A label dropped here would widen what a sweep
// deletes, so the set is asserted exactly rather than by presence.
func TestScaleLoadNamespaceLabelsAreComplete(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	got := ScaleLoadNamespaceLabels(loadRunID, token, loadCheck)
	want := map[string]string{
		labels.Name:       labels.ValueAICR,
		labels.ManagedBy:  labels.ValueValidator,
		labels.Component:  labels.ValueScaleLoad,
		labels.RunID:      loadRunID,
		labels.GPUTestRun: token,
		labels.ScaleCheck: ScaleCheckHash(loadCheck),
	}
	if !maps.Equal(got, want) {
		t.Errorf("ScaleLoadNamespaceLabels() = %v, want %v", got, want)
	}
	for k, v := range got {
		if len(v) > 63 {
			t.Errorf("label %s value %q is %d characters, over the 63-character limit", k, v, len(v))
		}
	}
	// A check name no label value could hold must still produce a legal one.
	long := ScaleLoadNamespaceLabels(loadRunID, token, strings.Repeat("a", 500))
	if len(long[labels.ScaleCheck]) != ScaleCheckHashLen {
		t.Errorf("scale-check label = %q, want %d characters", long[labels.ScaleCheck], ScaleCheckHashLen)
	}
}

// TestEveryProducedScaleLoadNamespaceIsRecognized pins the asymmetry that
// matters most on this path: a name ScaleLoadNamespace emits but
// IsScaleLoadNamespace refuses belongs to a namespace no guard accepts, so
// the run that created it can never reclaim it.
func TestEveryProducedScaleLoadNamespaceIsRecognized(t *testing.T) {
	iterations := []int{0, 1, 9, 10, 999999, 1000000, 1 << 40, math.MaxInt64}
	for _, iteration := range iterations {
		t.Run(strconv.Itoa(iteration), func(t *testing.T) {
			name := ScaleLoadNamespace(loadRunID, loadCheck, iteration)
			if len(name) > 63 {
				t.Fatalf("namespace %q is %d characters, past the DNS label limit", name, len(name))
			}
			if !IsScaleLoadNamespace(name, loadRunID, loadCheck) {
				t.Errorf("IsScaleLoadNamespace(%q) = false, want true: the run cannot reclaim its own namespace", name)
			}
		})
	}
}
