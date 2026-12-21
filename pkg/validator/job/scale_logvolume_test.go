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
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/validator/ctrf"
)

// countingHandler counts the records a logger emits.
type countingHandler struct{ n atomic.Int64 }

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingHandler) Handle(context.Context, slog.Record) error {
	h.n.Add(1)
	return nil
}
func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(string) slog.Handler      { return h }

// TestScaleSentinelLogVolumeIsBounded pins the ceiling, not the gating that
// happens to produce it. How many scale lines a pod prints is the pod's
// choice, and every one of them carries text the pod chose, so a per-line
// warning is a channel into the operator's terminal and the CI log. One
// thousand lines must not become one thousand records.
func TestScaleSentinelLogVolumeIsBounded(t *testing.T) {
	counter := &countingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(counter))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Each line would trip the unknown-cleanup warning and all four entry
	// caps if it were sanitized, and none carries the Job's nonce.
	residue := `"` + strings.Repeat(`a","`, 40) + `a"`
	var b strings.Builder
	for range 1000 {
		b.WriteString(ctrf.ScaleLinePrefix)
		b.WriteString(`not-the-nonce {"cleanup":"made-up","residue":[` + residue + `]}`)
		b.WriteString("\n")
	}

	if _, s := parseSentinels(b.String(), testScaleNonce); s.scale != nil {
		t.Fatal("a record without the Job's nonce was credited")
	}
	if got := counter.n.Load(); got > 4 {
		t.Errorf("1000 uncredited scale lines logged %d records, want at most 4", got)
	}
}

// TestCreditedScaleLineLogVolumeIsBounded is the other half of the ceiling.
// The validator container is given the Job's nonce, so a check that prints
// thousands of well-formed lines reaches the credited arm thousands of times
// — the one path a pod can drive without guessing anything. Sanitizing each
// of them would put the clamp's five warnings through the operator's log per
// line, which is the volume the drop path above is careful not to allow.
func TestCreditedScaleLineLogVolumeIsBounded(t *testing.T) {
	counter := &countingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(counter))
	t.Cleanup(func() { slog.SetDefault(prev) })

	residue := `"` + strings.Repeat(`a","`, 40) + `a"`
	var b strings.Builder
	for range 1000 {
		b.WriteString(ctrf.ScaleLinePrefix)
		b.WriteString(testScaleNonce + ` {"cleanup":"made-up","residue":[` + residue + `]}`)
		b.WriteString("\n")
	}

	_, s := parseSentinels(b.String(), testScaleNonce)
	if s.scale == nil {
		t.Fatal("a record carrying the Job's nonce was not credited")
	}
	if got := len(s.scale.Residue); got != defaults.ScaleMaxResidueEntries {
		t.Errorf("credited record kept %d residue entries, want the cap of %d",
			got, defaults.ScaleMaxResidueEntries)
	}
	// One unknown-cleanup warning plus one per clamped list.
	if got := counter.n.Load(); got > 5 {
		t.Errorf("1000 credited scale lines logged %d records, want at most 5", got)
	}
}
