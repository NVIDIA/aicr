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

package localformattest

import (
	stderrors "errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// RunProvenanceCases checks how a deployer writes provenance.yaml. generate
// bundles at least one chart into dir with checksums.txt on, and vendors the
// charts when vendor is true. It checks that:
//   - A vendored bundle has provenance.yaml on disk, listed in checksums.txt
//     and reported on the output.
//   - A bundle with nothing vendored has no provenance.yaml.
//   - When provenance.yaml cannot be written, generate returns no output and
//     the write error without wrapping it again.
func RunProvenanceCases(t *testing.T, generate func(t *testing.T, dir string, vendor bool) (*deployer.Output, error)) {
	t.Helper()
	t.Run("vendored bundle records provenance.yaml", func(t *testing.T) {
		dir := t.TempDir()
		output, err := generate(t, dir, true)
		if err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		path := filepath.Join(dir, localformat.ProvenanceFileName)
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("stat %s: %v", localformat.ProvenanceFileName, statErr)
		}
		if output.Provenance != localformat.ProvenanceFileName || !slices.Contains(output.Files, path) {
			t.Errorf("Provenance = %q, Files = %v, want %s in both", output.Provenance, output.Files, localformat.ProvenanceFileName)
		}
		sums, readErr := os.ReadFile(filepath.Join(dir, checksum.ChecksumFileName))
		if readErr != nil || !strings.Contains(string(sums), localformat.ProvenanceFileName) {
			t.Errorf("%s does not list %s (read error %v)", checksum.ChecksumFileName, localformat.ProvenanceFileName, readErr)
		}
	})
	t.Run("bundle with nothing vendored has no provenance.yaml", func(t *testing.T) {
		dir := t.TempDir()
		output, err := generate(t, dir, false)
		if err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, localformat.ProvenanceFileName)); !os.IsNotExist(statErr) {
			t.Errorf("stat %s = %v, want not exist", localformat.ProvenanceFileName, statErr)
		}
		if output.Provenance != "" {
			t.Errorf("Provenance = %q, want empty", output.Provenance)
		}
	})
	t.Run("unwritable provenance.yaml fails the bundle", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, localformat.ProvenanceFileName), 0o755); err != nil {
			t.Fatal(err)
		}
		output, err := generate(t, dir, true)
		errorstest.WantError(t, err, errors.ErrCodeInternal, localformat.ProvenanceFileName)
		if output != nil {
			t.Errorf("Generate() output = %+v, want nil", output)
		}
		// The write error's cause is the filesystem error, so a second wrap
		// around it shows up as a structured cause.
		if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			if _, nested := stderrors.AsType[*errors.StructuredError](se.Cause); nested {
				t.Errorf("Generate() error = %v, want the write error unwrapped", err)
			}
		}
	})
}
