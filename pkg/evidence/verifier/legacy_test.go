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

package verifier

import (
	"os"
	"path/filepath"
	"testing"
)

// legacyBundle returns a writable copy of the frozen schema 1.1.0 bundle for
// scenario. The fixtures record what an earlier emitter wrote, so they are never
// regenerated.
func legacyBundle(t *testing.T, scenario string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "legacy", "1.1.0", scenario))); err != nil {
		t.Fatalf("copy the legacy bundle %q: %v", scenario, err)
	}
	return dir
}

func TestLegacyBundlesVerify(t *testing.T) {
	tests := []struct {
		scenario string
		wantExit int
	}{
		{"all-pass", 0},
		{"all-skipped-live-phase", 0},
		{"check-fails", 1},
		{"fail-fast", 1},
	}
	for _, tt := range tests {
		t.Run(tt.scenario, func(t *testing.T) {
			result, err := Verify(t.Context(), VerifyOptions{Input: legacyBundle(t, tt.scenario)})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if result.Predicate == nil || result.Predicate.SchemaVersion != "1.1.0" {
				t.Fatalf("predicate = %+v, want schemaVersion 1.1.0: the fixture was regenerated", result.Predicate)
			}
			if result.Exit != tt.wantExit {
				t.Errorf("Exit = %d, want %d", result.Exit, tt.wantExit)
			}
			if result.FailureCause != nil {
				t.Errorf("FailureCause = %v, want nil", result.FailureCause)
			}
		})
	}
}
