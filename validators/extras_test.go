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

package validators

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	aicrerrors "aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/validator/ctrf"
)

// errWriter always fails, to exercise EmitExtra's write-error branch.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestEmitExtra(t *testing.T) {
	tests := []struct {
		name       string
		extra      map[string]string
		wantLine   bool // whether a sentinel line is expected
		wantParsed map[string]string
	}{
		{
			name:       "coverage counts",
			extra:      map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
			wantLine:   true,
			wantParsed: map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
		},
		{
			name:       "skip reason",
			extra:      map[string]string{"skipReason": "no-gpu-nodes"},
			wantLine:   true,
			wantParsed: map[string]string{"skipReason": "no-gpu-nodes"},
		},
		{
			name:     "empty map is a no-op",
			extra:    map[string]string{},
			wantLine: false,
		},
		{
			name:     "nil map is a no-op",
			extra:    nil,
			wantLine: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			orig := extrasOut
			extrasOut = &buf
			defer func() { extrasOut = orig }()

			if err := EmitExtra(tt.extra); err != nil {
				t.Fatalf("EmitExtra() error = %v", err)
			}

			out := buf.String()
			if !tt.wantLine {
				if out != "" {
					t.Errorf("expected no output, got %q", out)
				}
				return
			}

			if !strings.HasPrefix(out, ctrf.ExtraLinePrefix) {
				t.Fatalf("output %q missing prefix %q", out, ctrf.ExtraLinePrefix)
			}
			if !strings.HasSuffix(out, "\n") {
				t.Errorf("output %q must end in newline (single line contract)", out)
			}
			payload := strings.TrimSuffix(strings.TrimPrefix(out, ctrf.ExtraLinePrefix), "\n")
			var got map[string]string
			if err := json.Unmarshal([]byte(payload), &got); err != nil {
				t.Fatalf("payload %q is not valid JSON: %v", payload, err)
			}
			if len(got) != len(tt.wantParsed) {
				t.Fatalf("parsed %v, want %v", got, tt.wantParsed)
			}
			for k, v := range tt.wantParsed {
				if got[k] != v {
					t.Errorf("parsed[%q] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// TestEmitExtraWriteError covers the sink-write failure branch: a failed write
// must surface a wrapped ErrCodeInternal (which emitExtraOrWarn callers then
// swallow so a check's verdict is never flipped by a stdout write error).
func TestEmitExtraWriteError(t *testing.T) {
	orig := extrasOut
	extrasOut = errWriter{}
	defer func() { extrasOut = orig }()

	err := EmitExtra(map[string]string{"nodesValidated": "1"})
	if err == nil {
		t.Fatal("EmitExtra() = nil, want error when the sink write fails")
	}
	if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInternal {
		t.Errorf("EmitExtra() error = %v, want ErrCodeInternal", err)
	}
}

func TestEmitRuntimeProvenance(t *testing.T) {
	var buf bytes.Buffer
	orig := extrasOut
	extrasOut = &buf
	defer func() { extrasOut = orig }()

	if err := EmitRuntimeProvenance(nil); err != nil || buf.Len() != 0 {
		t.Fatalf("nil record must be a no-op: err=%v out=%q", err, buf.String())
	}
	in := &ctrf.RuntimeProvenance{ShippedDigest: "a", DerivedDigest: "b",
		OverriddenPaths: []string{"spec.containers[node].image"}, InheritedPaths: []string{"spec.hostNetwork"}}
	if err := EmitRuntimeProvenance(in); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSuffix(buf.String(), "\n")
	payload, ok := strings.CutPrefix(line, ctrf.ProvenanceLinePrefix)
	if !ok {
		t.Fatalf("line %q lacks the provenance prefix", line)
	}
	var got ctrf.RuntimeProvenance
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatal(err)
	}
	if got.ShippedDigest != "a" || got.DerivedDigest != "b" || len(got.OverriddenPaths) != 1 || len(got.InheritedPaths) != 1 {
		t.Errorf("round-trip = %+v", got)
	}
}

func TestEmitImage(t *testing.T) {
	var buf bytes.Buffer
	orig := extrasOut
	extrasOut = &buf
	defer func() { extrasOut = orig }()

	in := ctrf.PodImage{Image: "nvcr.io/nvidia/aiperf-bench:1.0",
		Digest: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	if err := EmitImage(in); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSuffix(buf.String(), "\n")
	payload, ok := strings.CutPrefix(line, ctrf.ImageLinePrefix)
	if !ok {
		t.Fatalf("line %q lacks the image prefix", line)
	}
	var got ctrf.PodImage
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatal(err)
	}
	if got != in {
		t.Errorf("round-trip = %+v, want %+v", got, in)
	}
}

// TestEmitScaleResult pins the one thing the orchestrator needs from this
// side of the pod boundary: the line carries the result nonce, so a record
// this process wrote can be told from one it relayed. A binary that never
// stamped emits a nonce-less line, which the orchestrator drops — the
// fail-closed direction.
func TestEmitScaleResult(t *testing.T) {
	origNonce := scaleNonce
	defer func() { scaleNonce = origNonce }()

	tests := []struct {
		name      string
		nonce     string
		record    *ctrf.ScaleResult
		wantEmpty bool
		wantNonce string
	}{
		{name: "a nil record writes nothing", nonce: "n1", wantEmpty: true},
		{
			name:      "a stamped binary carries its nonce",
			nonce:     "n1",
			record:    &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean},
			wantNonce: "n1",
		},
		{
			name:      "an unstamped binary carries none",
			nonce:     "",
			record:    &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean},
			wantNonce: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			orig := extrasOut
			extrasOut = &buf
			defer func() { extrasOut = orig }()
			scaleNonce = tt.nonce

			if err := EmitScaleResult(tt.record); err != nil {
				t.Fatalf("EmitScaleResult() = %v", err)
			}
			if tt.wantEmpty {
				if buf.Len() != 0 {
					t.Fatalf("nil record must be a no-op, wrote %q", buf.String())
				}
				return
			}

			line := strings.TrimSuffix(buf.String(), "\n")
			payload, ok := strings.CutPrefix(line, ctrf.ScaleLinePrefix)
			if !ok {
				t.Fatalf("line %q lacks the scale prefix", line)
			}
			nonce, record, found := strings.Cut(payload, " ")
			if !found {
				t.Fatalf("payload %q carries no nonce field", payload)
			}
			if nonce != tt.wantNonce {
				t.Errorf("nonce = %q, want %q", nonce, tt.wantNonce)
			}
			var got ctrf.ScaleResult
			if err := json.Unmarshal([]byte(record), &got); err != nil {
				t.Fatalf("record %q does not decode: %v", record, err)
			}
			if got.Cleanup != ctrf.ScaleCleanupClean {
				t.Errorf("Cleanup = %q, want %q", got.Cleanup, ctrf.ScaleCleanupClean)
			}
			if strings.Contains(record, "\n") {
				t.Error("the record must occupy exactly one line")
			}
		})
	}
}

// TestEmitScaleResultShedsUIDsRatherThanLoseTheRecord pins the choice the
// emit path makes when a record would exceed the cap the orchestrator's
// parser applies: an oversized line is dropped whole, so the window, the
// observed load, every condition result and the cleanup state would go with
// it. The UID samples are what gets shed, and the counts they sampled stay.
func TestEmitScaleResultShedsUIDsRatherThanLoseTheRecord(t *testing.T) {
	origNonce := scaleNonce
	defer func() { scaleNonce = origNonce }()
	scaleNonce = "n1"

	record := &ctrf.ScaleResult{Cleanup: ctrf.ScaleCleanupClean}
	for i := range defaults.ScaleMaxResultEntries {
		uids := make([]string, 0, defaults.ScaleMaxReplacementPodUIDs)
		for u := range defaults.ScaleMaxReplacementPodUIDs {
			uids = append(uids, fmt.Sprintf("3f1b0c%02d-9d4e-4a7b-8c2f-5e6a7b8c9d%02d", i, u))
		}
		record.Actions = append(record.Actions, ctrf.ScaleActionResult{
			Operation: "restart",
			Target:    "gpu-operator/Deployment/gpu-operator",
			IssuedAt:  "2026-01-01T00:00:00Z",
			Replacement: &ctrf.ScaleReplacement{
				Count: len(uids), PodUIDs: uids,
				ObservedAt: "2026-01-01T00:00:01Z", Complete: true,
			},
		})
	}
	// The premise: without shedding this record does not fit.
	full, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(full) <= defaults.ScaleResultMaxBytes {
		t.Fatalf("record is %d bytes, which already fits under %d: the test proves nothing",
			len(full), defaults.ScaleResultMaxBytes)
	}

	var buf bytes.Buffer
	orig := extrasOut
	extrasOut = &buf
	defer func() { extrasOut = orig }()
	if err := EmitScaleResult(record); err != nil {
		t.Fatalf("EmitScaleResult() = %v", err)
	}

	payload, ok := strings.CutPrefix(strings.TrimSuffix(buf.String(), "\n"), ctrf.ScaleLinePrefix)
	if !ok {
		t.Fatalf("line %q lacks the scale prefix", buf.String())
	}
	if len(payload) > defaults.ScaleResultMaxBytes {
		t.Fatalf("payload is %d bytes, over the %d the parser drops at",
			len(payload), defaults.ScaleResultMaxBytes)
	}
	_, emitted, _ := strings.Cut(payload, " ")
	var got ctrf.ScaleResult
	if err := json.Unmarshal([]byte(emitted), &got); err != nil {
		t.Fatalf("record does not decode: %v", err)
	}
	if len(got.Actions) != defaults.ScaleMaxResultEntries {
		t.Fatalf("Actions = %d, want %d: shedding must not drop actions",
			len(got.Actions), defaults.ScaleMaxResultEntries)
	}
	for i, a := range got.Actions {
		if a.Replacement == nil {
			t.Fatalf("Actions[%d].Replacement = nil: shedding the sample must not erase the observation", i)
		}
		if len(a.Replacement.PodUIDs) != 0 {
			t.Errorf("Actions[%d].PodUIDs = %d, want all of them shed", i, len(a.Replacement.PodUIDs))
		}
		if a.Replacement.Count != defaults.ScaleMaxReplacementPodUIDs {
			t.Errorf("Actions[%d].Count = %d, want %d: the count is the quantity and survives",
				i, a.Replacement.Count, defaults.ScaleMaxReplacementPodUIDs)
		}
	}
	// The caller's record is not the emitted one.
	if len(record.Actions[0].Replacement.PodUIDs) == 0 {
		t.Error("EmitScaleResult mutated the caller's record")
	}
}
