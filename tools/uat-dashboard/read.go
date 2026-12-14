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

package main

import (
	"io"
	"os"

	"aicr.run/pkg/errors"
)

// Input size caps.
//
// os.ReadFile allocates the whole file before anything can check its size,
// which the repository rules list as an anti-pattern for any attacker- or
// operator-influenced path. Every input here arrives from the workflow's
// working directory, so the realistic failure is a runaway `gh` output or a
// mistyped path pointing at something enormous, not an attack — but the cap
// costs nothing and turns an OOM into a named error.
//
// The ceilings are far above any real input: a 3-day run list is tens of KB
// and the largest job breakdown observed is under 1 MB.
const (
	maxRunsBytes   = 32 << 20
	maxDetailBytes = 32 << 20
	maxNotesBytes  = 1 << 20
)

// readBounded reads at most max bytes from path, failing rather than
// truncating when the file is larger. Truncation would hand a JSON or YAML
// parser a prefix that may still parse, producing a silently partial report.
func readBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // caller-supplied path; see package doc
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only handle

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "read "+path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"file exceeds the size cap: "+path)
	}
	return data, nil
}
