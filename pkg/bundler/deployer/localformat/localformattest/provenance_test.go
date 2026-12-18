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
	"os"
	"path/filepath"
	"testing"

	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/localformat"
)

// TestRunProvenanceCases checks that RunProvenanceCases passes against a
// generate that records provenance.yaml the way a deployer does.
func TestRunProvenanceCases(t *testing.T) {
	RunProvenanceCases(t, func(t *testing.T, dir string, vendor bool) (*deployer.Output, error) {
		chart := filepath.Join(dir, "Chart.yaml")
		if err := os.WriteFile(chart, []byte("name: a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		output := &deployer.Output{Files: []string{chart}}
		var records []localformat.VendorRecord
		if vendor {
			records = []localformat.VendorRecord{{Name: "a", Chart: "a", Version: "1", Repository: "https://r", SHA256: "x"}}
		}
		if err := localformat.WriteAndRecordProvenance(t.Context(), dir, records, output); err != nil {
			return nil, err
		}
		if err := checksum.WriteChecksums(t.Context(), dir, output); err != nil {
			return nil, err
		}
		return output, nil
	})
}
