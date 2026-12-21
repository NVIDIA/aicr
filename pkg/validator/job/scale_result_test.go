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

package job

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
)

// testScaleNonce stands in for the nonce the orchestrator gives the Job and
// only the validator container can read.
const testScaleNonce = "nonce-0123456789"

// scaleLine renders s as the sentinel line a stamped check would print.
func scaleLine(t *testing.T, s *ctrf.ScaleResult) string {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal scale result: %v", err)
	}
	return ctrf.ScaleLinePrefix + testScaleNonce + " " + string(data)
}

// TestParseScaleSentinelStripsOrchestratorFields is the acceptance for the
// ownership rule: a pod that claims the definition digest, the runner
// identity, the interpretation version or its own execution state has every
// one of those claims discarded, while what it actually observed survives.
func TestParseScaleSentinelStripsOrchestratorFields(t *testing.T) {
	claimed := &ctrf.ScaleResult{
		DefinitionDigest:      "0000000000000000000000000000000000000000000000000000000000000000",
		Runner:                ctrf.ScaleRunnerIdentity{Type: "kube-burner", Version: "v9.9.9", SHA256: "beef"},
		InterpretationVersion: 42,
		Execution:             ctrf.ScaleExecutionStarted,
		Window:                &ctrf.ScaleWindow{Start: "2026-01-01T00:00:00Z", End: "2026-01-01T00:01:00Z"},
		ObservedLoad:          []ctrf.ScaleQuantity{{Name: "ready-nodes", Unit: "nodes", Value: 300}},
		Conditions:            []ctrf.ScaleConditionResult{{Observation: "podLifecycle", Field: "restarts", Value: "== 0", Met: true}},
		Actions:               []ctrf.ScaleActionResult{{Operation: "delete-pod", Target: "ns/a"}},
		Cleanup:               ctrf.ScaleCleanupResidue,
		Residue:               []string{"ns/aicr-scale-0000"},
	}

	_, s := parseSentinels(scaleLine(t, claimed), testScaleNonce)
	got := s.scale
	if got == nil {
		t.Fatal("scale sentinel was dropped, want it parsed")
	}

	if got.DefinitionDigest != "" {
		t.Errorf("DefinitionDigest = %q, want it stripped", got.DefinitionDigest)
	}
	if got.Runner != (ctrf.ScaleRunnerIdentity{}) {
		t.Errorf("Runner = %+v, want it stripped", got.Runner)
	}
	if got.InterpretationVersion != 0 {
		t.Errorf("InterpretationVersion = %d, want it stripped", got.InterpretationVersion)
	}
	if got.Execution != "" {
		t.Errorf("Execution = %q, want it stripped", got.Execution)
	}

	if got.Window == nil || got.Window.Start != claimed.Window.Start {
		t.Errorf("Window = %+v, want the pod's own observation kept", got.Window)
	}
	if len(got.ObservedLoad) != 1 || got.ObservedLoad[0].Value != 300 {
		t.Errorf("ObservedLoad = %+v, want the pod's own observation kept", got.ObservedLoad)
	}
	if len(got.Conditions) != 1 || !got.Conditions[0].Met {
		t.Errorf("Conditions = %+v, want the pod's own evaluation kept", got.Conditions)
	}
	if len(got.Actions) != 1 || got.Actions[0].Operation != "delete-pod" {
		t.Errorf("Actions = %+v, want the pod's own record kept", got.Actions)
	}
	if got.Cleanup != ctrf.ScaleCleanupResidue || len(got.Residue) != 1 {
		t.Errorf("cleanup = %q/%v, want the pod's own record kept", got.Cleanup, got.Residue)
	}
}

// TestParseScaleSentinelBounds pins every cap applied to a pod-supplied
// record: oversized lines are dropped outright, over-long lists truncated and
// over-long strings bounded.
func TestParseScaleSentinelBounds(t *testing.T) {
	long := strings.Repeat("x", defaults.ScaleMaxResultFieldBytes*2)

	tests := []struct {
		name  string
		line  string
		check func(t *testing.T, got *ctrf.ScaleResult)
	}{
		{
			name: "oversized payload is dropped",
			line: ctrf.ScaleLinePrefix + testScaleNonce + " " + `{"cleanup":"` + strings.Repeat("y", defaults.ScaleResultMaxBytes) + `"}`,
			check: func(t *testing.T, got *ctrf.ScaleResult) {
				if got != nil {
					t.Errorf("scale = %+v, want the oversized line dropped", got)
				}
			},
		},
		{
			name: "malformed payload is dropped",
			line: ctrf.ScaleLinePrefix + testScaleNonce + " " + `{"cleanup":`,
			check: func(t *testing.T, got *ctrf.ScaleResult) {
				if got != nil {
					t.Errorf("scale = %+v, want the malformed line dropped", got)
				}
			},
		},
		{
			name: "over-long lists are truncated",
			line: ctrf.ScaleLinePrefix + testScaleNonce + " " + string(mustJSON(t, &ctrf.ScaleResult{
				ObservedLoad: makeQuantities(defaults.ScaleMaxResultEntries + 5),
				Residue:      makeResidue(defaults.ScaleMaxResidueEntries + 5),
			})),
			check: func(t *testing.T, got *ctrf.ScaleResult) {
				if got == nil {
					t.Fatal("scale sentinel was dropped, want it parsed")
				}
				if len(got.ObservedLoad) != defaults.ScaleMaxResultEntries {
					t.Errorf("ObservedLoad length = %d, want %d", len(got.ObservedLoad), defaults.ScaleMaxResultEntries)
				}
				if len(got.Residue) != defaults.ScaleMaxResidueEntries {
					t.Errorf("Residue length = %d, want %d", len(got.Residue), defaults.ScaleMaxResidueEntries)
				}
			},
		},
		{
			name: "over-long strings are bounded",
			line: ctrf.ScaleLinePrefix + testScaleNonce + " " + string(mustJSON(t, &ctrf.ScaleResult{
				// Cleanup is NOT here: it is a closed set, not a bounded
				// string, so an over-long value reads as unreadable rather
				// than as a truncated state. See
				// TestSanitizeScaleResultClosesTheCleanupSet.
				Cleanup:      ctrf.ScaleCleanupResidue,
				Residue:      []string{long},
				ObservedLoad: []ctrf.ScaleQuantity{{Name: long, Unit: long, ObservedAt: long}},
				Window:       &ctrf.ScaleWindow{Start: long, End: long},
				Conditions:   []ctrf.ScaleConditionResult{{Observation: long, Field: long, Value: long, Detail: long}},
				Actions:      []ctrf.ScaleActionResult{{Operation: long, Target: long, IssuedAt: long}},
			})),
			check: func(t *testing.T, got *ctrf.ScaleResult) {
				if got == nil {
					t.Fatal("scale sentinel was dropped, want it parsed")
				}
				for name, value := range map[string]string{
					"Residue[0]":                 got.Residue[0],
					"ObservedLoad[0].Name":       got.ObservedLoad[0].Name,
					"ObservedLoad[0].Unit":       got.ObservedLoad[0].Unit,
					"ObservedLoad[0].ObservedAt": got.ObservedLoad[0].ObservedAt,
					"Window.Start":               got.Window.Start,
					"Conditions[0].Detail":       got.Conditions[0].Detail,
					"Actions[0].Target":          got.Actions[0].Target,
					"Conditions[0].Observation":  got.Conditions[0].Observation,
				} {
					if len(value) >= len(long) {
						t.Errorf("%s was not bounded (%d bytes)", name, len(value))
					}
					if !strings.Contains(value, "truncated") {
						t.Errorf("%s = %q, want the truncation marker", name, value)
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s := parseSentinels(tt.line, testScaleNonce)
			tt.check(t, s.scale)
		})
	}
}

// TestParseScaleSentinelLastWins pins that a later record replaces an earlier
// one and that the lines never reach Stdout.
func TestParseScaleSentinelLastWins(t *testing.T) {
	logs := strings.Join([]string{
		"starting",
		scaleLine(t, &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupPending}),
		scaleLine(t, &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean}),
		"done",
	}, "\n")

	cleaned, s := parseSentinels(logs, testScaleNonce)

	if s.scale == nil || s.scale.Cleanup != ctrf.ScaleCleanupClean {
		t.Errorf("scale = %+v, want the last record", s.scale)
	}
	if strings.Contains(cleaned, ctrf.ScaleLinePrefix) {
		t.Errorf("cleaned logs still carry the sentinel: %q", cleaned)
	}
	if cleaned != "starting\ndone" {
		t.Errorf("cleaned = %q, want the human lines only", cleaned)
	}
}

// TestClassifyExecution pins the asymmetry: never-started may be claimed only
// from an unbroken observation, and a running sighting without the stamp is
// still unknown.
func TestClassifyExecution(t *testing.T) {
	tests := []struct {
		name     string
		sawStamp bool
		obs      pod.JobExecution
		want     string
	}{
		{"stamp alone proves it started", true, pod.JobExecution{}, ctrf.ScaleExecutionStarted},
		{"stamp wins over a broken observation", true, pod.JobExecution{Continuous: false}, ctrf.ScaleExecutionStarted},
		{"continuous observation with no sighting", false, pod.JobExecution{Continuous: true}, ctrf.ScaleExecutionNeverStarted},
		{"broken observation with no sighting", false, pod.JobExecution{Continuous: false}, ctrf.ScaleExecutionUnknown},
		{"continuous sighting without the stamp", false, pod.JobExecution{Continuous: true, SawRunning: true}, ctrf.ScaleExecutionUnknown},
		{"broken sighting without the stamp", false, pod.JobExecution{SawRunning: true}, ctrf.ScaleExecutionUnknown},
		{"nothing observed at all", false, pod.JobExecution{}, ctrf.ScaleExecutionUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyExecution(tt.sawStamp, tt.obs); got != tt.want {
				t.Errorf("ClassifyExecution(%v, %+v) = %q, want %q", tt.sawStamp, tt.obs, got, tt.want)
			}
		})
	}
}

// TestAppendExecution pins the suffix wording, that only never-started
// carries a reason, and that the whole message stays bounded with the suffix
// intact.
func TestAppendExecution(t *testing.T) {
	long := strings.Repeat("z", defaults.ScaleMaxResultFieldBytes*2)

	tests := []struct {
		name     string
		msg      string
		state    string
		obs      pod.JobExecution
		want     string
		wantTail string
	}{
		{
			name:  "unknown carries no detail",
			msg:   "timeout: validator did not complete",
			state: ctrf.ScaleExecutionUnknown,
			obs:   pod.JobExecution{PendingReason: "Unschedulable", PendingMessage: "no nodes"},
			want:  "timeout: validator did not complete (execution unknown)",
		},
		{
			name:  "started carries no detail",
			msg:   "base",
			state: ctrf.ScaleExecutionStarted,
			obs:   pod.JobExecution{PendingReason: "Unschedulable"},
			want:  "base (execution started)",
		},
		{
			name:  "never-started names the reason and message",
			msg:   "base",
			state: ctrf.ScaleExecutionNeverStarted,
			obs:   pod.JobExecution{PendingReason: "Unschedulable", PendingMessage: "0/3 nodes are available"},
			want:  "base (execution never-started: Unschedulable: 0/3 nodes are available)",
		},
		{
			name:  "never-started with no reason observed",
			msg:   "base",
			state: ctrf.ScaleExecutionNeverStarted,
			obs:   pod.JobExecution{},
			want:  "base (execution never-started)",
		},
		{
			name:     "an over-long base is trimmed, never the suffix",
			msg:      strings.Repeat("b", defaults.ValidatorMaxTerminationMsgBytes*2),
			state:    ctrf.ScaleExecutionUnknown,
			obs:      pod.JobExecution{},
			wantTail: " (execution unknown)",
		},
		{
			name:     "an over-long pending reason is bounded",
			msg:      "base",
			state:    ctrf.ScaleExecutionNeverStarted,
			obs:      pod.JobExecution{PendingReason: long},
			wantTail: ")",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appendExecution(tt.msg, tt.state, tt.obs)
			if tt.want != "" && got != tt.want {
				t.Errorf("appendExecution() = %q, want %q", got, tt.want)
			}
			if tt.wantTail != "" && !strings.HasSuffix(got, tt.wantTail) {
				t.Errorf("appendExecution() = %q, want suffix %q", got, tt.wantTail)
			}
			if len(got) > defaults.ValidatorMaxTerminationMsgBytes {
				t.Errorf("appendExecution() is %d bytes, over the %d cap",
					len(got), defaults.ValidatorMaxTerminationMsgBytes)
			}
		})
	}
}

func mustJSON(t *testing.T, s *ctrf.ScaleResult) []byte {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal scale result: %v", err)
	}
	return data
}

func makeQuantities(n int) []ctrf.ScaleQuantity {
	out := make([]ctrf.ScaleQuantity, n)
	for i := range out {
		out[i] = ctrf.ScaleQuantity{Name: "q", Value: float64(i)}
	}
	return out
}

func makeResidue(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "ns/object"
	}
	return out
}

// TestScaleRecordRequiresTheJobNonce is the acceptance for the relay hole:
// the scale record is the one pod payload a later phase signs, so a line that
// does not carry the Job's own nonce must not reach the result, however well
// formed it is. The check's own stamp does not vouch for it — a check relays
// the stdout of the load generator it starts, and that process cannot read
// the nonce, because publishStamps unsets it before the check runs.
func TestScaleRecordRequiresTheJobNonce(t *testing.T) {
	record := &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean}
	body := string(mustJSON(t, record))
	stamp := func(nonce string) string {
		data, err := json.Marshal(map[string]string{
			ctrf.ExtraKeyResultSchema: "1",
			ctrf.ExtraKeyResultNonce:  nonce,
		})
		if err != nil {
			t.Fatalf("marshal stamp: %v", err)
		}
		return ctrf.ExtraLinePrefix + string(data)
	}

	tests := []struct {
		name         string
		jobNonce     string
		logs         string
		wantCredited bool
	}{
		{
			name:     "the container's own line is credited",
			jobNonce: testScaleNonce,
			logs: strings.Join([]string{
				stamp(testScaleNonce),
				ctrf.ScaleLinePrefix + testScaleNonce + " " + body,
			}, "\n"),
			wantCredited: true,
		},
		{
			name:     "a relayed line with a guessed nonce is dropped under a valid stamp",
			jobNonce: testScaleNonce,
			logs: strings.Join([]string{
				stamp(testScaleNonce),
				ctrf.ScaleLinePrefix + "guessed-nonce " + body,
			}, "\n"),
		},
		{
			name:         "a line carrying no nonce is dropped",
			jobNonce:     testScaleNonce,
			logs:         stamp(testScaleNonce) + "\n" + ctrf.ScaleLinePrefix + body,
			wantCredited: false,
		},
		{
			// Selection is by nonce, so last-wins applies only among the
			// container's own lines. Were it applied first and the nonce
			// checked after, any process whose output the check relays could
			// delete the evidence by printing a well-formed line — a denial
			// channel needing no knowledge of the nonce.
			name:     "a later relay cannot displace the container's record",
			jobNonce: testScaleNonce,
			logs: strings.Join([]string{
				stamp(testScaleNonce),
				ctrf.ScaleLinePrefix + testScaleNonce + " " + body,
				ctrf.ScaleLinePrefix + "guessed-nonce " + string(mustJSON(t,
					&ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupPending})),
			}, "\n"),
			wantCredited: true,
		},
		{
			name:     "last-wins still holds among the container's own lines",
			jobNonce: testScaleNonce,
			logs: strings.Join([]string{
				stamp(testScaleNonce),
				ctrf.ScaleLinePrefix + testScaleNonce + " " + string(mustJSON(t,
					&ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupPending})),
				ctrf.ScaleLinePrefix + testScaleNonce + " " + body,
			}, "\n"),
			wantCredited: true,
		},
		{
			name:     "a Job with no nonce credits nothing",
			jobNonce: "",
			logs:     ctrf.ScaleLinePrefix + " " + body,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Deployer{resultNonce: tt.jobNonce}
			result := &ctrf.ValidatorResult{}
			d.applyLogSentinels(result, tt.logs, "pod-a")

			switch {
			case tt.wantCredited && result.Scale == nil:
				t.Fatal("Scale = nil, want the container's record credited")
			case tt.wantCredited && result.Scale.Cleanup != ctrf.ScaleCleanupClean:
				t.Errorf("Scale.Cleanup = %q, want %q", result.Scale.Cleanup, ctrf.ScaleCleanupClean)
			case !tt.wantCredited && result.Scale != nil:
				t.Fatalf("Scale = %+v, want it dropped as uncreditable", result.Scale)
			}
		})
	}
}

// TestSanitizeScaleResultClosesTheCleanupSet pins that Cleanup is read as a
// state and not as free text: a pod that invents one leaves the record
// saying the honest thing, that cleanup could not be read.
func TestSanitizeScaleResultClosesTheCleanupSet(t *testing.T) {
	tests := []struct {
		name    string
		claimed string
		want    string
	}{
		{"clean survives", ctrf.ScaleCleanupClean, ctrf.ScaleCleanupClean},
		{"residue survives", ctrf.ScaleCleanupResidue, ctrf.ScaleCleanupResidue},
		{"pending survives", ctrf.ScaleCleanupPending, ctrf.ScaleCleanupPending},
		{"unreadable survives", ctrf.ScaleCleanupUnreadable, ctrf.ScaleCleanupUnreadable},
		{"an invented state reads as unreadable", "spotless", ctrf.ScaleCleanupUnreadable},
		{"an empty state reads as unreadable", "", ctrf.ScaleCleanupUnreadable},
		{"a near miss is not accepted", "Clean", ctrf.ScaleCleanupUnreadable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s := parseSentinels(scaleLine(t, &ctrf.ScaleResult{Cleanup: tt.claimed}), testScaleNonce)
			if s.scale == nil {
				t.Fatal("scale sentinel was dropped")
			}
			if s.scale.Cleanup != tt.want {
				t.Errorf("Cleanup = %q, want %q", s.scale.Cleanup, tt.want)
			}
		})
	}
}

// TestSanitizeScaleResultStripsTerminalControl pins that pod-supplied text
// cannot carry an escape sequence into an operator's terminal or a rendered
// report. Every string on the record goes through the same bound, so one
// nested case stands for the rest alongside the top-level ones.
func TestSanitizeScaleResultStripsTerminalControl(t *testing.T) {
	const attack = "a\x1b[2Kb\x00c\td\ne"
	in := &ctrf.ScaleResult{
		Cleanup:      ctrf.ScaleCleanupResidue,
		Residue:      []string{attack},
		Window:       &ctrf.ScaleWindow{Start: attack, End: attack},
		ObservedLoad: []ctrf.ScaleQuantity{{Name: attack, Unit: attack, ObservedAt: attack}},
		Conditions:   []ctrf.ScaleConditionResult{{Observation: attack, Field: attack, Value: attack, Detail: attack}},
		Actions:      []ctrf.ScaleActionResult{{Operation: attack, Target: attack, IssuedAt: attack}},
	}

	_, s := parseSentinels(scaleLine(t, in), testScaleNonce)
	if s.scale == nil {
		t.Fatal("scale sentinel was dropped")
	}

	for name, got := range map[string]string{
		"residue[0]":           s.scale.Residue[0],
		"window.start":         s.scale.Window.Start,
		"observedLoad[0].name": s.scale.ObservedLoad[0].Name,
		"conditions[0].detail": s.scale.Conditions[0].Detail,
		"actions[0].target":    s.scale.Actions[0].Target,
	} {
		if strings.ContainsAny(got, "\x1b\x00\t\n") {
			t.Errorf("%s = %q, want every non-graphic rune replaced", name, got)
		}
		if !strings.HasPrefix(got, "a") || !strings.Contains(got, "b") {
			t.Errorf("%s = %q, want the readable text kept", name, got)
		}
	}
}

// TestSanitizeScaleResultCapsEveryList pins the caps on the lists a pod
// controls. Without them a single record can carry an unbounded number of
// entries into a ConfigMap and every rendered report downstream.
func TestSanitizeScaleResultCapsEveryList(t *testing.T) {
	over := defaults.ScaleMaxResultEntries + 10
	in := &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean}
	for i := range over {
		in.ObservedLoad = append(in.ObservedLoad, ctrf.ScaleQuantity{Name: strconv.Itoa(i)})
		in.Conditions = append(in.Conditions, ctrf.ScaleConditionResult{Field: strconv.Itoa(i)})
		in.Actions = append(in.Actions, ctrf.ScaleActionResult{Operation: strconv.Itoa(i)})
	}
	for i := range defaults.ScaleMaxResidueEntries + 10 {
		in.Residue = append(in.Residue, strconv.Itoa(i))
	}

	_, s := parseSentinels(scaleLine(t, in), testScaleNonce)
	if s.scale == nil {
		t.Fatal("scale sentinel was dropped")
	}

	for name, got := range map[string]int{
		"observedLoad": len(s.scale.ObservedLoad),
		"conditions":   len(s.scale.Conditions),
		"actions":      len(s.scale.Actions),
	} {
		if got != defaults.ScaleMaxResultEntries {
			t.Errorf("len(%s) = %d, want the cap %d", name, got, defaults.ScaleMaxResultEntries)
		}
	}
	if got := len(s.scale.Residue); got != defaults.ScaleMaxResidueEntries {
		t.Errorf("len(residue) = %d, want the cap %d", got, defaults.ScaleMaxResidueEntries)
	}
	// The cap keeps the FIRST entries, so a pod cannot push the earliest
	// observations out of the record by appending.
	if s.scale.ObservedLoad[0].Name != "0" {
		t.Errorf("observedLoad[0].name = %q, want the first entry kept", s.scale.ObservedLoad[0].Name)
	}
}

// TestExecutionStateRespectsAnInterruptedRun pins that the orchestrator does
// not blame the cluster for a run it stopped itself. Continuity is what
// licenses the never-started claim, and an operator's Ctrl-C truncates the
// observation window to however much of the run had elapsed — a pod that had
// not started yet may have been seconds away.
//
// A deadline expiry is the opposite case and must still yield never-started:
// the orchestrator waited exactly as long as it promised to.
func TestExecutionStateRespectsAnInterruptedRun(t *testing.T) {
	whole := pod.JobExecution{Continuous: true, SawRunning: false}

	tests := []struct {
		name     string
		cause    error
		stamped  bool
		observed pod.JobExecution
		want     string
	}{
		{
			name:     "a deadline still licenses never-started",
			cause:    context.DeadlineExceeded,
			observed: whole,
			want:     ctrf.ScaleExecutionNeverStarted,
		},
		{
			name:     "an interrupted run cannot claim never-started",
			cause:    errors.New(errors.ErrCodeCanceled, "interrupted"),
			observed: whole,
			want:     ctrf.ScaleExecutionUnknown,
		},
		{
			name:     "a bare context cancellation cannot either",
			cause:    context.Canceled,
			observed: whole,
			want:     ctrf.ScaleExecutionUnknown,
		},
		{
			name:     "the stamp survives an interruption",
			cause:    context.Canceled,
			stamped:  true,
			observed: whole,
			want:     ctrf.ScaleExecutionStarted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Deployer{execution: tt.observed, sawResultStamp: tt.stamped}
			got := d.ExecutionState(tt.cause)
			if got != tt.want {
				t.Errorf("execution = %q, want %q", got, tt.want)
			}
		})
	}
}

// A replacement record is pod-supplied like everything else in the result:
// the UID sample is capped, its strings are bounded, and a count that is not
// a quantity of pods is floored. The nil case is the load-bearing one — it
// is how the pod says nothing watched for a replacement, and bounding must
// not turn it into an observation of none.
func TestSanitizeScaleResultBoundsTheReplacement(t *testing.T) {
	uids := make([]string, 0, defaults.ScaleMaxReplacementPodUIDs+10)
	// The first two carry what the per-UID bounding is for: a terminal
	// escape, and a UID past the field cap. A sample of short clean strings
	// would pass whether the bounding ran or not.
	uids = append(uids,
		"uid\x1b[2K",
		strings.Repeat("u", defaults.ScaleMaxResultFieldBytes*2))
	for i := range defaults.ScaleMaxReplacementPodUIDs + 8 {
		uids = append(uids, strconv.Itoa(i))
	}
	in := &ctrf.ScaleResult{
		Cleanup: ctrf.ScaleCleanupClean,
		Actions: []ctrf.ScaleActionResult{
			{Operation: "restart", Target: "ns/Deployment/a", Replacement: &ctrf.ScaleReplacement{
				Count: -5, PodUIDs: uids, Detail: "lost\x1b[2Kcontinuity",
				ObservedAt: "2026-01-01T00:00:00Z",
			}},
			{Operation: "restart", Target: "ns/Deployment/b"},
		},
	}

	_, s := parseSentinels(scaleLine(t, in), testScaleNonce)
	if s.scale == nil || len(s.scale.Actions) != 2 {
		t.Fatalf("scale = %+v, want both actions", s.scale)
	}

	got := s.scale.Actions[0].Replacement
	if got == nil {
		t.Fatal("replacement = nil, want the bounded record")
	}
	if got.Count != 0 {
		t.Errorf("count = %d, want a negative count floored to 0", got.Count)
	}
	if len(got.PodUIDs) != defaults.ScaleMaxReplacementPodUIDs {
		t.Errorf("len(podUIDs) = %d, want the cap %d",
			len(got.PodUIDs), defaults.ScaleMaxReplacementPodUIDs)
	}
	if strings.Contains(got.Detail, "\x1b") {
		t.Errorf("detail = %q, still carries a terminal escape", got.Detail)
	}
	if strings.Contains(got.PodUIDs[0], "\x1b") {
		t.Errorf("podUIDs[0] = %q, still carries a terminal escape", got.PodUIDs[0])
	}
	// boundScaleField keeps the cap's worth and then says what it dropped,
	// so a bounded field is the cap plus that marker -- shorter than the
	// input, but not itself under the cap.
	if oversized := got.PodUIDs[1]; !strings.Contains(oversized, "truncated") ||
		len(oversized) >= defaults.ScaleMaxResultFieldBytes*2 {

		t.Errorf("len(podUIDs[1]) = %d, want the %d-byte UID truncated at %d with a marker",
			len(oversized), defaults.ScaleMaxResultFieldBytes*2, defaults.ScaleMaxResultFieldBytes)
	}
	if got.ObservedAt != "2026-01-01T00:00:00Z" {
		t.Errorf("observedAt = %q, want the instant unchanged", got.ObservedAt)
	}
	if s.scale.Actions[1].Replacement != nil {
		t.Errorf("replacement = %+v, want nil kept as nil", s.scale.Actions[1].Replacement)
	}
}

// The number of actions in a record, and of records in a run, are both the
// pod's to choose. Warning once per action would hand the operator's log to
// the pod -- the same reason parseSentinels reports its first drop and
// counts the rest.
func TestSanitizeScaleResultWarnsOncePerRecordNotPerAction(t *testing.T) {
	const actions = 20
	uids := make([]string, 0, defaults.ScaleMaxReplacementPodUIDs+5)
	for i := range defaults.ScaleMaxReplacementPodUIDs + 5 {
		uids = append(uids, strconv.Itoa(i))
	}
	in := &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean}
	for range actions {
		in.Actions = append(in.Actions, ctrf.ScaleActionResult{
			Operation: "restart", Target: "ns/Deployment/a",
			Replacement: &ctrf.ScaleReplacement{Count: -1, PodUIDs: uids},
		})
	}

	var buf bytes.Buffer
	prev := slog.Default()
	// Deferred, not restored inline: scaleLine calls t.Fatalf on a marshal
	// failure, and a Goexit from here would leave every later test in the
	// package writing into this buffer.
	defer slog.SetDefault(prev)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	_, s := parseSentinels(scaleLine(t, in), testScaleNonce)

	if s.scale == nil || len(s.scale.Actions) != actions {
		t.Fatalf("scale = %+v, want all %d actions", s.scale, actions)
	}
	for _, phrase := range []string{"negative replacement count", "replacement pod UIDs"} {
		if got := strings.Count(buf.String(), phrase); got != 1 {
			t.Errorf("logged %q %d times for %d actions, want once for the record", phrase, got, actions)
		}
	}
}

// TestSanitizeScaleReplacementReconcilesTheCountWithItsSample pins the one
// shape a reader cannot resolve for themselves: a record claiming fewer
// replacements than the UIDs it names. The sample is the half an operator
// can check against the cluster, so the count is raised to meet it rather
// than the sample cut to meet the count.
func TestSanitizeScaleReplacementReconcilesTheCountWithItsSample(t *testing.T) {
	tests := []struct {
		name        string
		in          *ctrf.ScaleReplacement
		wantCount   int
		wantUIDs    int
		wantClamped int
	}{
		{
			name:      "a count below its own sample is raised to it",
			in:        &ctrf.ScaleReplacement{Count: 0, PodUIDs: []string{"a", "b", "c"}},
			wantCount: 3, wantUIDs: 3,
		},
		{
			name:      "a count above its sample is left alone: the sample is a sample",
			in:        &ctrf.ScaleReplacement{Count: 40, PodUIDs: []string{"a", "b"}},
			wantCount: 40, wantUIDs: 2,
		},
		{
			// Not raised to the sample: a pod that sent a negative count is
			// not one whose sample vouches for a positive one.
			name:        "a negative count is floored, not raised to its sample",
			in:          &ctrf.ScaleReplacement{Count: -7, PodUIDs: []string{"a", "b"}},
			wantCount:   0,
			wantUIDs:    2,
			wantClamped: 1,
		},
		{
			name:        "a negative count with no sample is the honest floor",
			in:          &ctrf.ScaleReplacement{Count: -7},
			wantCount:   0,
			wantClamped: 1,
		},
		{
			name:      "a watched action that saw nothing stays a zero, not a nil",
			in:        &ctrf.ScaleReplacement{Count: 0, Complete: true},
			wantCount: 0,
		},
		{
			// The raise reads the sample as a set of pods. A pod that pads
			// it with one UID repeated would otherwise have the
			// orchestrator assert, in signed evidence, four replacements
			// nobody observed.
			name:      "a sample padded with repeats raises the count by one pod, not by four",
			in:        &ctrf.ScaleReplacement{Count: 0, PodUIDs: []string{"a", "a", "a", "a"}},
			wantCount: 1, wantUIDs: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clamped, _ := sanitizeScaleReplacement(tt.in)
			if tt.in.Count != tt.wantCount {
				t.Errorf("Count = %d, want %d", tt.in.Count, tt.wantCount)
			}
			if len(tt.in.PodUIDs) != tt.wantUIDs {
				t.Errorf("PodUIDs = %d, want %d", len(tt.in.PodUIDs), tt.wantUIDs)
			}
			if clamped != tt.wantClamped {
				t.Errorf("clamped = %d, want %d", clamped, tt.wantClamped)
			}
		})
	}

	// A count the sample cannot vouch for still survives the rebuild, and
	// so does every other field: the rebuild is a filter on which fields
	// may pass, not on their values.
	full := &ctrf.ScaleReplacement{
		Count: 9, PodUIDs: []string{"a"}, ObservedAt: "2026-01-01T00:00:00Z",
		Complete: true, Detail: "watched",
	}
	sanitizeScaleReplacement(full)
	if full.ObservedAt == "" || !full.Complete || full.Detail != "watched" || full.Count != 9 {
		t.Errorf("rebuild dropped a permitted field: %+v", full)
	}
}
