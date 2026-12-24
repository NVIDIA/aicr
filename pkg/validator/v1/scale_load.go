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
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"aicr.run/pkg/validator/labels"
)

// ScaleLoadNamespacePrefix starts the name of every namespace a scale
// scenario's generated load lives in. ADR-033 requires `aicr sweep` to
// recognize each supported scale namespace prefix, so the prefix is a
// contract between the producer and the sweeper, not a convention.
const ScaleLoadNamespacePrefix = "aicr-scale"

// ScaleCheckHashLen is the length of the hex check hash in a scale load
// namespace name. Four characters is enough to keep two checks of one run
// apart (the run suffix already separates runs) while leaving the whole name
// comfortably inside the 63-character DNS label limit.
const ScaleCheckHashLen = 4

// ScaleCheckHash returns the short hex hash of a scale check name. The name
// itself cannot go into the namespace name or into a label value: a check
// name may exceed the 63-character label limit, and may contain characters a
// label value forbids. The hash is deterministic, so a retry of the same check
// under the same run reclaims its own namespace instead of leaking the first
// one.
func ScaleCheckHash(check string) string {
	sum := sha256.Sum256([]byte(check))
	return hex.EncodeToString(sum[:])[:ScaleCheckHashLen]
}

// ScaleMaxIterationDigits is the longest iteration ScaleLoadNamespace may
// append, in digits. Any Go int fits: int64 tops out at 19 digits.
// The bound is the 63-character DNS label limit, not a policy on how much
// load a scenario may generate: the fixed part of the name takes 25
// characters, leaving 38 for the iteration. It is shared with
// scaleLoadNamespaceTail so the producer cannot emit a name the recognizer
// refuses — a namespace no guard accepts is one nothing can ever reclaim.
const ScaleMaxIterationDigits = 38

// ScaleLoadNamespace returns the namespace a scale check's generated load
// lives in: "aicr-scale-<8-hex run suffix>-<4-hex check hash>", with
// "-<iteration>" appended when iteration is positive. Iteration 0 means the
// scenario generates a single namespace and names it without a suffix.
func ScaleLoadNamespace(runID, check string, iteration int) string {
	name := ScaleLoadNamespacePrefix + "-" + WorkloadNamespaceSuffix(runID) + "-" + ScaleCheckHash(check)
	if iteration > 0 {
		name += "-" + strconv.Itoa(iteration)
	}
	return name
}

// scaleLoadNamespaceTail matches what must follow "aicr-scale-<run suffix>-":
// the check hash, optionally followed by an iteration. The iteration is
// leading-zero-free so exactly one spelling of a name exists, and so a
// crafted name cannot pass by padding; its length stops at the DNS label
// limit, which is every iteration ScaleLoadNamespace can produce.
var scaleLoadNamespaceTail = regexp.MustCompile(
	`^([0-9a-f]{4})(?:-([1-9][0-9]{0,` + strconv.Itoa(ScaleMaxIterationDigits-1) + `}))?$`)

// IsScaleLoadNamespace reports whether name is one a scale run derives for
// check under runID. It is the destructive-path guard: an ownership label
// alone proves nothing, because anyone can stamp a label on a namespace they
// own, so the name must also reconstruct from the run and the check before
// anything deletes it.
//
// Modeled on IsRunWorkloadNamespace, and like it, it fails closed: an empty
// run ID or check, a name with any other prefix, an unexpected run suffix, a
// check hash that is not exactly four lowercase hex characters, or trailing
// text of any other shape all report false.
func IsScaleLoadNamespace(name, runID, check string) bool {
	if check == "" {
		return false
	}
	return IsScaleLoadNamespaceForCheckHash(name, runID, ScaleCheckHash(check))
}

// IsScaleLoadNamespaceForCheckHash is IsScaleLoadNamespace for a caller that
// holds the check hash rather than the check name — `aicr sweep`, which reads
// the hash from the namespace's own ownership label and has no way back to the
// name that produced it. Requiring the label's hash to equal the one in the
// name is what keeps that path from degrading into a bare shape match.
func IsScaleLoadNamespaceForCheckHash(name, runID, checkHash string) bool {
	if runID == "" || len(checkHash) != ScaleCheckHashLen {
		return false
	}
	tail, found := strings.CutPrefix(name, ScaleLoadNamespacePrefix+"-"+WorkloadNamespaceSuffix(runID)+"-")
	if !found {
		return false
	}
	m := scaleLoadNamespaceTail.FindStringSubmatch(tail)
	return m != nil && m[1] == checkHash
}

// ScaleLoadNamespaceLabels returns the ownership labels a scale run stamps on
// every namespace its generated load lives in. Producer and sweeper share this
// one constructor on purpose: the sweeper deletes only what carries the whole
// set, so a label added on one side and not the other would either leak the
// namespace or, worse, widen what the sweeper accepts.
//
// token is the run's labels.GPUTestRun value, the same random token every
// per-run test namespace carries, which is what makes a scale load namespace
// visible to the sweeper's server-side selector in the first place. It must be
// 32 lowercase hex characters: the sweeper matches that shape before it will
// accept a namespace as its own, so a producer that stamps anything else
// creates a namespace the sweeper leaks rather than reclaims. The constructor
// cannot reject one, having no error to return, which is why the requirement
// is stated here rather than enforced.
func ScaleLoadNamespaceLabels(runID, token, check string) map[string]string {
	return map[string]string{
		labels.Name:       labels.ValueAICR,
		labels.ManagedBy:  labels.ValueValidator,
		labels.Component:  labels.ValueScaleLoad,
		labels.RunID:      runID,
		labels.GPUTestRun: token,
		labels.ScaleCheck: ScaleCheckHash(check),
	}
}
