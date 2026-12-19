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

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestValidateCmdRejectsPoolConfigurationBeforeClusterAccess(t *testing.T) {
	tests := []struct {
		name   string
		flags  []string
		legacy bool
	}{
		{name: "live capture"},
		{name: "offline", flags: []string{"--no-cluster"}},
		{name: "selected phase", flags: []string{"--phase", "performance"}},
		{name: "skipped checks and ignored failures", flags: []string{"--skip-check", "gpu-operator-health", "--fail-on-error=false"}},
		{name: "legacy control", legacy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			server := newRecordingAPIServer(t)
			kubeconfig := server.writeKubeconfig(t, dir)
			t.Setenv("KUBECONFIG", kubeconfig)
			source := skipPreflightRecipeYAML
			if !tt.legacy {
				source = strings.Replace(source, "    overrides:\n", "    overrides:\n      poolConfiguration: {}\n", 1)
			}
			file := filepath.Join(dir, "recipe.yaml")
			if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "results.json")
			args := []string{"aicr", "validate", "--recipe", file, "--kubeconfig", kubeconfig, "--output", output}
			args = append(args, tt.flags...)
			err := RootCommand().Run(t.Context(), args)
			if tt.legacy {
				if len(server.seen()) == 0 {
					t.Fatalf("legacy control did not reach fake cluster: %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), "multi-pool validation is not yet supported") {
				t.Fatal(err)
			}
			if seen := server.seen(); len(seen) != 0 {
				t.Fatalf("unsupported recipe contacted cluster: %v", seen)
			}
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Fatalf("validation output created: %v", err)
			}
		})
	}
}
