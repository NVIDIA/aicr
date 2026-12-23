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

package baselinetest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

// recordingTB captures failures without stopping the test that owns it.
type recordingTB struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
}

func TestCompareWritesWithUpdate(t *testing.T) {
	t.Setenv(updateEnv, "1")
	path := filepath.Join(t.TempDir(), "nested", "golden.json")
	Compare(t, path, []byte("{}\n"))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden not written: %v", err)
	}
	if string(got) != "{}\n" {
		t.Errorf("golden = %q, want %q", got, "{}\n")
	}
}

func TestCompareFailsWithoutUpdate(t *testing.T) {
	t.Setenv(updateEnv, "")
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(existing, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		path string
	}{
		{"missing golden", filepath.Join(dir, "missing.json")},
		{"differing bytes", existing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingTB{TB: t}
			Compare(rec, tt.path, []byte("new\n"))
			if len(rec.errors) != 1 {
				t.Fatalf("failures = %d (%q), want 1", len(rec.errors), rec.errors)
			}
			if !strings.Contains(rec.errors[0], updateEnv+"=1") {
				t.Errorf("failure %q does not name %s=1", rec.errors[0], updateEnv)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.json")); !os.IsNotExist(err) {
		t.Errorf("Compare wrote a golden without %s: %v", updateEnv, err)
	}
	if got, _ := os.ReadFile(existing); string(got) != "old\n" {
		t.Errorf("Compare overwrote a golden without %s: %q", updateEnv, got)
	}
}

func TestNormalizeReportIsIdempotent(t *testing.T) {
	b := ctrf.NewBuilder("aicr", "test", "deployment")
	b.AddResult(&ctrf.ValidatorResult{Name: "a", ExitCode: 0})
	r := b.Build()
	r.Results.Tests[0].Duration = 1234

	NormalizeReport(r)
	if r.Timestamp != FixedTime {
		t.Errorf("Timestamp = %q, want %q", r.Timestamp, FixedTime)
	}
	if r.Results.Summary.Start != fixedMillis || r.Results.Summary.Stop != fixedMillis {
		t.Errorf("Summary start/stop = %d/%d, want %d", r.Results.Summary.Start, r.Results.Summary.Stop, fixedMillis)
	}
	if r.Results.Tests[0].Duration != 0 {
		t.Errorf("Duration = %d, want 0", r.Results.Tests[0].Duration)
	}
	first := MarshalGolden(t, r)
	NormalizeReport(r)
	if second := MarshalGolden(t, r); !bytes.Equal(first, second) {
		t.Errorf("second normalization changed the report:\n%s\n%s", first, second)
	}
	NormalizeReport(nil)
}

func TestCheckScenarioSet(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	for _, s := range []string{"all-pass", "check-fails"} {
		if err := os.MkdirAll(filepath.Join(src, s), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, s, phasesFile), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{"check-fails", "stray"} {
		if err := os.MkdirAll(filepath.Join(root, s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rec := &recordingTB{TB: t}
	checkScenarioSet(rec, src, root)
	joined := strings.Join(rec.errors, "\n")
	if !strings.Contains(joined, "all-pass") || !strings.Contains(joined, "stray") {
		t.Errorf("failures %q do not name both all-pass and stray", rec.errors)
	}
}

func TestLoadRoundTrip(t *testing.T) {
	want := Run{
		Phases: []Phase{{Phase: "deployment", Status: ctrf.StatusPassed, Report: ctrf.NewBuilder("aicr", "test", "deployment").Build()}},
		Error:  &RunError{Code: "CANCELED", Message: "validation interrupted"},
	}
	NormalizeReport(want.Phases[0].Report)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, phasesFile), MarshalGolden(t, want), 0o600); err != nil {
		t.Fatal(err)
	}
	got := loadFrom(t, dir)
	if !bytes.Equal(MarshalGolden(t, got), MarshalGolden(t, want)) {
		t.Errorf("round trip changed the run:\n%s\n%s", MarshalGolden(t, got), MarshalGolden(t, want))
	}
}

func TestDirLocatesBaselineFixtures(t *testing.T) {
	want := filepath.Join("pkg", "validator", "testdata", "baseline")
	if got := filepath.Clean(Dir()); !strings.HasSuffix(got, want) || !filepath.IsAbs(got) {
		t.Errorf("Dir() = %q, want an absolute path ending in %q", got, want)
	}
	if got := RecipePath(); filepath.Dir(got) != Dir() || filepath.Base(got) != recipeFile {
		t.Errorf("RecipePath() = %q, want %s under Dir()", got, recipeFile)
	}
}

func TestCommittedScenarios(t *testing.T) {
	scenarios := Scenarios(t)
	if !slices.Contains(scenarios, "all-pass") || !slices.Contains(scenarios, "interrupted") {
		t.Fatalf("Scenarios() = %v, want the committed baseline scenarios", scenarios)
	}
	if run := Load(t, "all-pass"); len(run.Phases) == 0 || run.Error != nil {
		t.Errorf("Load(all-pass) = %+v, want phases and no error", run)
	}
	if run := Load(t, "interrupted"); run.Error == nil || run.Error.Code != "CANCELED" {
		t.Errorf("Load(interrupted).Error = %+v, want CANCELED", run.Error)
	}
	CheckScenarioSet(t, Dir())
}

func TestMarshalGoldenKeepsTokensLiteral(t *testing.T) {
	got := string(MarshalGolden(t, map[string]string{"digest": "<catalog-digest>"}))
	if !strings.Contains(got, `"<catalog-digest>"`) {
		t.Errorf("MarshalGolden escaped the token: %s", got)
	}
}
