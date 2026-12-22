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

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const assessTestScan = `{"matches": [], "source": {"type": "image", "target": {
  "userInput": "registry.example/app:v1",
  "repoDigests": ["registry.example/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"],
  "architecture": "amd64", "os": "linux"}}, "descriptor": {"name": "grype", "version": "0.124.0"}}`

func TestAssessCmdRegisteredWithFlags(t *testing.T) {
	var found bool
	for _, c := range newRootCmd().Commands {
		if c.Name == "assess" {
			found = true
		}
	}
	if !found {
		t.Fatal("assess is not registered on the root command")
	}
	for _, name := range []string{"recipe", flagScanResults, flagImagePlatform, flagOffline, flagMinSeverity, flagDigestsFrom, flagFormat, flagOutput, "data", "with", "external-only", "config", "kubeconfig"} {
		if !slicesContainsFlag(assessCmd().Flags, name) {
			t.Errorf("assess lacks --%s", name)
		}
	}
}

func slicesContainsFlag(flags []cli.Flag, name string) bool {
	for _, f := range flags {
		if flagMatchesName(f, name) {
			return true
		}
	}
	return false
}

func TestParseImagePlatforms(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{
		{"one", []string{"linux/arm64"}, []string{"linux/arm64"}, false},
		{"variant and comma list", []string{"linux/arm64/v8, linux/amd64"}, []string{"linux/arm64/v8", "linux/amd64"}, false},
		{"no architecture", []string{"linux"}, nil, true},
		{"empty part", []string{"linux//v8"}, nil, true},
		{"too many parts", []string{"linux/arm64/v8/x"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseImagePlatforms(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("platforms = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReadScanResults(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.json", "a.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(assessTestScan), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a scan"), 0o600); err != nil {
		t.Fatal(err)
	}
	single := filepath.Join(t.TempDir(), "single.json")
	if err := os.WriteFile(single, []byte(assessTestScan), 0o600); err != nil {
		t.Fatal(err)
	}

	scans, err := readScanResults(t.Context(), []string{dir, single})
	if err != nil {
		t.Fatalf("readScanResults: %v", err)
	}
	names := make([]string, 0, len(scans))
	for _, s := range scans {
		names = append(names, filepath.Base(s.Name))
	}
	if want := []string{"a.json", "b.json", "single.json"}; !reflect.DeepEqual(names, want) {
		t.Errorf("scans = %v, want %v: a directory's JSON files, sorted, then the file", names, want)
	}

	literal := filepath.Join(t.TempDir(), "scans[1]")
	if err = os.Mkdir(literal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(literal, "c.json"), []byte(assessTestScan), 0o600); err != nil {
		t.Fatal(err)
	}
	if scans, err = readScanResults(t.Context(), []string{literal}); err != nil || len(scans) != 1 {
		t.Errorf("a directory named like a glob pattern read %d scans, err %v; want 1", len(scans), err)
	}

	if _, err = readScanResults(t.Context(), []string{filepath.Join(dir, "missing.json")}); errorstest.ReportedCode(err) != errors.ErrCodeNotFound {
		t.Errorf("missing file error = %v, want not found", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err = os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = readScanResults(t.Context(), []string{bad}); errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("malformed file error = %v, want invalid request", err)
	}
}

func TestIncompleteMessage(t *testing.T) {
	a := &aicr.ImageAssessment{}
	a.Coverage.Unresolved = 2
	a.Coverage.UnscannedPlatforms = 1
	a.Coverage.IncompleteComponents = []string{"gpu-operator"}
	got := incompleteMessage(a)
	for _, want := range []string{"2 images without a digest", "1 required image platforms without a scan", "(gpu-operator)"} {
		if !strings.Contains(got, want) {
			t.Errorf("message %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "missing a required platform") {
		t.Errorf("message %q names a gap with a zero count", got)
	}
}

// An empty recipe assessed offline is complete: the report is written and the
// command exits 0, with the scan that matches nothing listed.
func TestRunAssessCmd(t *testing.T) {
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\ncomponentRefs: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanPath := filepath.Join(dir, "scan.json")
	if err := os.WriteFile(scanPath, []byte(assessTestScan), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	root := newRootCmd()
	root.Writer = &out
	err := root.Run(t.Context(), []string{"aicr", "assess", "--recipe", recipePath, "--offline",
		"--image-platform", "linux/amd64", "--scan-results", scanPath, "--format", "json"})
	if err != nil {
		t.Fatalf("assess: %v", err)
	}
	var doc struct {
		APIVersion     string `json:"apiVersion"`
		Kind           string `json:"kind"`
		MinSeverity    string `json:"minSeverity"`
		UnmatchedScans []struct {
			Name string `json:"name"`
		} `json:"unmatchedScans"`
	}
	if err = json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out.String())
	}
	if doc.Kind != "ImageAssessment" || doc.APIVersion != "aicr.run/v1beta1" || len(doc.UnmatchedScans) != 1 {
		t.Errorf("document = %+v, want an ImageAssessment listing the unmatched scan", doc)
	}
	if doc.MinSeverity != "High" {
		t.Errorf("minSeverity = %q, want High by default", doc.MinSeverity)
	}
	err = newRootCmd().Run(t.Context(), []string{"aicr", "assess", "--recipe", recipePath, "--offline",
		"--min-severity", "severe"})
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("--min-severity severe error = %v, want invalid request", err)
	}

	err = newRootCmd().Run(t.Context(), []string{"aicr", "assess", "--recipe", recipePath, "--format", "table"})
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("--format table error = %v, want invalid request", err)
	}
	for _, flag := range []string{"config", "data", "kubeconfig"} {
		err = newRootCmd().Run(t.Context(), []string{"aicr", "assess", "--recipe", recipePath,
			"--" + flag, "a", "--" + flag, "b"})
		if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
			t.Errorf("repeated --%s error = %v, want invalid request", flag, err)
		}
	}
}

func TestRunAssessCmdDigestsFrom(t *testing.T) {
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\ncomponentRefs: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inventoryPath := filepath.Join(dir, "inventory.json")
	assess := func(args ...string) error {
		return newRootCmd().Run(t.Context(), append([]string{"aicr", "assess", "--recipe", recipePath, "--offline",
			"--image-platform", "linux/amd64"}, args...))
	}
	if err := assess("--format", "json", "--output", inventoryPath); err != nil {
		t.Fatalf("inventory: %v", err)
	}
	if err := assess("--"+flagDigestsFrom, inventoryPath); err != nil {
		t.Errorf("assess reusing the inventory: %v", err)
	}

	var inventory map[string]any
	data, err := os.ReadFile(inventoryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &inventory); err != nil {
		t.Fatal(err)
	}
	inventory["criteria"] = "service=other"
	otherPath := filepath.Join(dir, "other-recipe.json")
	if data, err = json.Marshal(inventory); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(otherPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	errorstest.WantError(t, assess("--"+flagDigestsFrom, otherPath), errors.ErrCodeInvalidRequest, `"service=other"`)

	notAnAssessment := filepath.Join(dir, "recipe-as-assessment.yaml")
	if err := os.WriteFile(notAnAssessment, []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	errorstest.WantError(t, assess("--"+flagDigestsFrom, notAnAssessment), errors.ErrCodeInvalidRequest, `kind "RecipeResult"`)
	errorstest.WantError(t, assess("--"+flagDigestsFrom, filepath.Join(dir, "missing.json")), errors.ErrCodeNotFound, "missing.json")
	errorstest.WantError(t, assess("--"+flagDigestsFrom, inventoryPath, "--"+flagDigestsFrom, inventoryPath),
		errors.ErrCodeInvalidRequest, flagDigestsFrom)
}
