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
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"

	"aicr.run/pkg/defaults"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
)

// extrasOut is the destination for the sentinel lines. Run sets it to bypass
// its output filter. Nil means the CURRENT os.Stdout (the pod-boundary
// transport the orchestrator reads back), resolved at write time so a test
// that swaps os.Stdout for a pipe captures the line. Tests in this package
// set it directly instead.
var extrasOut io.Writer

func sentinelOut() io.Writer {
	if extrasOut != nil {
		return extrasOut
	}
	return os.Stdout
}

// EmitExtra writes extra to stdout as one ctrf.ExtraLinePrefix line, which the
// orchestrator parses into ctrf.TestResult.Extra. Keys are the ExtraKey*
// constants, and values must take the shapes documented on
// ctrf.TestResult.Extra. Calls merge, a later value winning per key, except
// ExtraKeyResultSchema, which the orchestrator reads from the runner's own
// stamp only. An empty extra writes nothing.
func EmitExtra(extra map[string]string) error {
	return emitSentinel(ctrf.ExtraLinePrefix, extra, len(extra) == 0, "extra")
}

// EmitRuntimeProvenance writes a derived runtime's RuntimeProvenance record as
// a single JSON line prefixed with ctrf.ProvenanceLinePrefix. The orchestrator
// parses it into ctrf.TestResult.RuntimeProvenance, which survives minimal
// redaction under the bounded rules in pkg/evidence/redact (sha256 digests,
// template KEYS only — never values). A nil record is a no-op.
func EmitRuntimeProvenance(p *ctrf.RuntimeProvenance) error {
	return emitSentinel(ctrf.ProvenanceLinePrefix, p, p == nil, "runtime provenance")
}

// EmitImage writes img to stdout as one ctrf.ImageLinePrefix line, which the
// orchestrator appends to ctrf.TestResult.Images when img passes
// ctrf.PodImage.Valid, fits under defaults.ValidatorMaxImageRecords, and the
// result's resultSchema stamp passes ctrf.TrustsReportedImages and carries the
// Job's result nonce. A log rotated past that stamp records no image. Call it
// once for each pod the validator launched whose image produced the check's
// result.
func EmitImage(img ctrf.PodImage) error {
	return emitSentinel(ctrf.ImageLinePrefix, img, false, "image")
}

// scaleNonce is the v1.ResultNonceEnv value publishStamps read, which
// EmitScaleResult stamps on every scale line so the orchestrator can tell a
// line this process wrote from one it relayed. Set once, before the check
// runs and before publishStamps unsets the variable, so a process the check
// starts does not INHERIT it. That is not secrecy: such a process can still
// read the value from /proc/<ppid>/environ (see ClassifyExecution in
// pkg/validator/job). Empty in a binary that did not stamp, whose scale
// lines the orchestrator then drops.
var scaleNonce string

func setScaleNonce(nonce string) { scaleNonce = nonce }

// EmitScaleResult writes a scale scenario's ctrf.ScaleResult as a single JSON
// line prefixed with ctrf.ScaleLinePrefix and the result nonce, which only
// this process can supply. The orchestrator parses the last valid one whose
// nonce is the Job's into ctrf.TestResult.Scale, after stripping the fields
// it owns — the definition digest, the runner identity, the interpretation
// version and the execution state — and bounding every list and string, so a
// check only reports what it observed. A nil record is a no-op.
//
// A line the orchestrator judges oversized is dropped whole, taking the
// window, the observed load, every condition result and the cleanup state
// with it -- and a scenario that reports no record has its pass withheld,
// so the run fails over a line it could have sent. Only the replacement pod
// UIDs are shed to avoid that: of everything the record carries they alone
// are a sample rather than a quantity, since the replacement count says how
// many pods rolled and the UIDs only make that count checkable against the
// cluster.
func EmitScaleResult(s *ctrf.ScaleResult) error {
	return emitSentinel(ctrf.ScaleLinePrefix+scaleNonce+" ", shedUIDsIfOversized(s), s == nil, "scale result")
}

// shedUIDsIfOversized returns s without its replacement pod UIDs when the
// line it would produce exceeds defaults.ScaleResultMaxBytes, and s itself
// otherwise. A record that is still oversized without them is emitted as it
// is: nothing else in it is a sample, so there is nothing left to shed that
// would not cost the orchestrator an observation.
func shedUIDsIfOversized(s *ctrf.ScaleResult) *ctrf.ScaleResult {
	if s == nil {
		return nil
	}
	data, err := json.Marshal(s)
	// A record that cannot be marshaled is emitSentinel's error to report.
	if err != nil || len(scaleNonce)+1+len(data) <= defaults.ScaleResultMaxBytes {
		return s
	}
	out := s.Clone()
	shed := 0
	for i := range out.Actions {
		if r := out.Actions[i].Replacement; r != nil {
			shed += len(r.PodUIDs)
			r.PodUIDs = nil
		}
	}
	if shed > 0 {
		slog.Warn("shed replacement pod UIDs to keep the scale record inside the sentinel cap",
			"uids", shed, "cap", defaults.ScaleResultMaxBytes)
	}
	return out
}

func emitSentinel(prefix string, payload any, empty bool, what string) error {
	if empty {
		return nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to marshal validator "+what, err)
	}
	if _, err := fmt.Fprintln(sentinelOut(), prefix+string(data)); err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to write validator "+what, err)
	}
	return nil
}
