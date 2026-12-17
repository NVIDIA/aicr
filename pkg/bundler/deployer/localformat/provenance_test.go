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

package localformat

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestWriteAndRecordProvenance(t *testing.T) {
	records := []VendorRecord{
		{Name: "a", Chart: "a", Version: "1", Repository: "https://r", SHA256: "x"},
	}
	tests := []struct {
		name       string
		records    []VendorRecord
		expired    bool
		canceled   bool
		missingDir bool
		wantCode   errors.ErrorCode
	}{
		{name: "records", records: records},
		{name: "no records"},
		{name: "no records with an expired deadline", expired: true},
		{name: "expired deadline", records: records, expired: true, wantCode: errors.ErrCodeTimeout},
		{name: "canceled context", records: records, canceled: true, wantCode: errors.ErrCodeCanceled},
		{name: "missing output directory", records: records, missingDir: true, wantCode: errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.missingDir {
				dir = filepath.Join(dir, "missing")
			}
			deadline := time.Now().Add(time.Hour)
			if tt.expired {
				deadline = time.Now().Add(-time.Hour)
			}
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			if tt.canceled {
				cancel()
			}
			const priorSize = 7
			output := &deployer.Output{Files: []string{"prior"}, TotalSize: priorSize}

			err := WriteAndRecordProvenance(ctx, dir, tt.records, output)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("WriteAndRecordProvenance() error = %v", err)
			}

			path := filepath.Join(dir, ProvenanceFileName)
			info, statErr := os.Stat(path)
			if tt.wantCode != "" || len(tt.records) == 0 {
				if !os.IsNotExist(statErr) {
					t.Errorf("stat %s = %v, want not exist", ProvenanceFileName, statErr)
				}
				if !slices.Equal(output.Files, []string{"prior"}) || output.TotalSize != priorSize || output.Provenance != "" {
					t.Errorf("output changed = %+v", output)
				}
				return
			}
			if statErr != nil {
				t.Fatal(statErr)
			}
			if !slices.Equal(output.Files, []string{"prior", path}) {
				t.Errorf("Files = %v, want [prior %s]", output.Files, path)
			}
			if output.TotalSize != priorSize+info.Size() {
				t.Errorf("TotalSize = %d, want %d", output.TotalSize, priorSize+info.Size())
			}
			if output.Provenance != ProvenanceFileName {
				t.Errorf("Provenance = %q, want %q", output.Provenance, ProvenanceFileName)
			}
		})
	}
}

func TestWriteProvenance(t *testing.T) {
	dir := t.TempDir()

	// Records intentionally out of name order; writer must sort.
	records := []VendorRecord{
		{Name: "zoo", Chart: "zoo", Version: "1", Repository: "https://r/z", SHA256: "z"},
		{Name: "alpha", Chart: "alpha", Version: "2", Repository: "oci://r/a", SHA256: "a"},
	}

	path, size, err := WriteProvenance(context.Background(), dir, records)
	if err != nil {
		t.Fatalf("WriteProvenance: %v", err)
	}
	if size <= 0 {
		t.Errorf("size = %d, want > 0", size)
	}
	if filepath.Base(path) != ProvenanceFileName {
		t.Errorf("unexpected basename: got %s, want %s", filepath.Base(path), ProvenanceFileName)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var got provenanceFile
	if err := yaml.Unmarshal(body, &got); err != nil {
		t.Fatalf("parse: %v\n%s", err, body)
	}
	if got.APIVersion != ProvenanceAPIVersion {
		t.Errorf("apiVersion = %q, want %q", got.APIVersion, ProvenanceAPIVersion)
	}
	if got.Kind != ProvenanceKind {
		t.Errorf("kind = %q, want %q", got.Kind, ProvenanceKind)
	}
	if len(got.VendoredCharts) != 2 {
		t.Fatalf("got %d entries, want 2", len(got.VendoredCharts))
	}
	if got.VendoredCharts[0].Name != "alpha" || got.VendoredCharts[1].Name != "zoo" {
		t.Errorf("entries not sorted by name: %+v", got.VendoredCharts)
	}
}

func TestWriteProvenance_EmptyRejected(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := WriteProvenance(context.Background(), dir, nil); err == nil {
		t.Error("expected error for empty records slice")
	}
}

func TestWriteProvenance_RespectsCanceledContext(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := WriteProvenance(ctx, dir, []VendorRecord{
		{Name: "a", Chart: "a", Version: "1", Repository: "https://r", SHA256: "x"},
	})
	if err == nil {
		t.Fatal("expected error when context is already canceled")
	}
}
