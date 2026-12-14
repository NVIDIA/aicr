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
	"strings"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

// aicr validate over the standalone fixture kept outside the repository, given
// with --data and --external-only, reports the deployment checks of the
// fixture's validator catalog: only secondary-network-attachment. A lost
// --external-only would report the embedded catalog's checks instead.
func TestValidateCmdPlansTheStandaloneFixtureChecks(t *testing.T) {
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

// aicr validate --bundle reads the bundle that deployed the recipe before any
// cluster work: a Flux bundle of the same recipe is accepted, and a directory
// that is not a bundle fails the run instead of being ignored.
func TestValidateCmdReadsTheDeployingBundle(t *testing.T) {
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
	bundleDir := filepath.Join(dir, "bundle")
	if err = RootCommand().Run(t.Context(), []string{"aicr", "bundle", "--recipe", recipePath,
		"--data", fixture, "--external-only", "--deployer", "flux", "--repo", "https://github.com/example/bundles.git",
		"--output", bundleDir}); err != nil {
		t.Fatalf("aicr bundle: %v", err)
	}
	snapshotPath := filepath.Join(dir, "snapshot.yaml")
	if err = os.WriteFile(snapshotPath, []byte("kind: Snapshot\napiVersion: aicr.run/v1\nmetadata:\n  version: test\n"+
		"measurements:\n  - type: K8s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	validate := func(bundle string) error {
		return RootCommand().Run(t.Context(), []string{"aicr", "validate",
			"--recipe", recipePath, "--snapshot", snapshotPath, "--no-cluster", "--phase", "deployment",
			"--data", fixture, "--external-only", "--bundle", bundle, "--output", filepath.Join(dir, "ctrf.json")})
	}
	if err = validate(bundleDir); err != nil {
		t.Errorf("aicr validate --bundle <flux bundle>: %v", err)
	}
	if err = validate(t.TempDir()); err == nil || !strings.Contains(err.Error(), "bundle-info.yaml") {
		t.Errorf("aicr validate --bundle <not a bundle> error = %v, want it to name bundle-info.yaml", err)
	}
	err = RootCommand().Run(t.Context(), []string{"aicr", "validate",
		"--recipe", recipePath, "--snapshot", snapshotPath, "--no-cluster", "--phase", "deployment",
		"--data", fixture, "--external-only", "--bundle", bundleDir, "--bundle", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "--bundle can only be specified once") {
		t.Errorf("aicr validate with --bundle twice error = %v, want it refused", err)
	}
}
