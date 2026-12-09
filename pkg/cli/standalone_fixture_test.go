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
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/ctrf"
)

// aicr validate over the standalone fixture kept outside the repository, given
// with --data and --external-only, plans the deployment checks of that
// catalog's validator catalog and overlay: only secondary-network-attachment.
// A lost --external-only would plan the embedded catalog's checks instead.
func TestValidateCmdPlansTheStandaloneFixtureChecks(t *testing.T) {
	// The host's allowlists would otherwise fence the fixture's criteria.
	for _, name := range []string{recipe.EnvAllowedAccelerators, recipe.EnvAllowedServices, recipe.EnvAllowedIntents, recipe.EnvAllowedOSTypes} {
		t.Setenv(name, "")
	}
	fixture, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	if err = RootCommand().Run(t.Context(), []string{"aicr", "recipe",
		"--data", fixture, "--external-only", "--service", "eks", "--intent", "training", "--output", recipePath}); err != nil {
		t.Fatalf("aicr recipe: %v", err)
	}
	snapshotPath := filepath.Join(dir, "snapshot.yaml")
	if err = os.WriteFile(snapshotPath, []byte("kind: Snapshot\napiVersion: aicr.run/v1\nmetadata:\n  version: test\n"+
		"measurements:\n  - type: K8s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(dir, "ctrf.json")
	if err = RootCommand().Run(t.Context(), []string{"aicr", "validate",
		"--recipe", recipePath, "--snapshot", snapshotPath, "--no-cluster", "--phase", "deployment",
		"--data", fixture, "--external-only", "--output", reportPath}); err != nil {
		t.Fatalf("aicr validate: %v", err)
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report ctrf.Report
	if err = json.Unmarshal(data, &report); err != nil {
		t.Fatalf("parse %s: %v", reportPath, err)
	}
	checks := make([]string, 0, len(report.Results.Tests))
	for _, test := range report.Results.Tests {
		checks = append(checks, test.Name)
	}
	if !slices.Equal(checks, []string{"secondary-network-attachment"}) {
		t.Errorf("planned checks = %v, want only the fixture's secondary-network-attachment", checks)
	}
}
