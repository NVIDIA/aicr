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

// Package baselinetest supports the golden baseline of today's validation and
// evidence outputs (ADR-034 adoption step 2, #3923).
//
// pkg/validator's tests run fixed scenarios through the real orchestration and
// write each scenario's phase results to testdata/baseline/<scenario>/phases.json
// under this package's parent. Downstream packages read those committed files
// as input and pin their own outputs, so a behavior change shows up as a golden
// diff in every package it reaches. The package imports only pkg/validator/ctrf,
// so pkg/validator's own tests can use it.
//
// AICR_UPDATE_GOLDEN=1 rewrites goldens. Regenerate pkg/validator's first,
// then the packages that read them.
package baselinetest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"aicr.run/pkg/validator/ctrf"
)

// FixedTime replaces every report timestamp, so goldens do not move between runs.
const FixedTime = "2026-01-01T00:00:00Z"

const (
	updateEnv  = "AICR_UPDATE_GOLDEN"
	phasesFile = "phases.json"
	recipeFile = "recipe.yaml"

	regenerateHint = "regenerate with " + updateEnv + "=1, in order: " +
		"go test -count=1 ./pkg/validator/ ./pkg/validator/v1/ -run Baseline, then " +
		"go test -count=1 ./pkg/cli/ ./pkg/evidence/... -run Baseline"
)

var fixedMillis = func() int64 {
	t, err := time.Parse(time.RFC3339, FixedTime)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}()

// Phase is one phase of a scenario's run: the phase, its status and its CTRF report.
type Phase struct {
	Phase  string       `json:"phase"`
	Status string       `json:"status"`
	Report *ctrf.Report `json:"report"`
}

// RunError is the code and message of the error a scenario's run returned.
type RunError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Run is a scenario's recorded outcome: its phases in order, and the error the
// run returned, or nil.
type Run struct {
	Phases []Phase   `json:"phases"`
	Error  *RunError `json:"error"`
}

// Dir returns the absolute path of pkg/validator/testdata/baseline.
func Dir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("baselinetest: cannot locate its source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "testdata", "baseline")
}

// RecipePath returns the path of the frozen representative recipe.
func RecipePath() string {
	return filepath.Join(Dir(), recipeFile)
}

// Scenarios returns the sorted names of the scenarios that have a phases.json.
func Scenarios(t testing.TB) []string {
	t.Helper()
	return scenariosIn(t, Dir())
}

func scenariosIn(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read baseline scenarios in %s: %v", dir, err)
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), phasesFile)); err == nil {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names
}

// Load reads a scenario's committed phases.json.
func Load(t testing.TB, scenario string) Run {
	t.Helper()
	return loadFrom(t, filepath.Join(Dir(), scenario))
}

func loadFrom(t testing.TB, dir string) Run {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, phasesFile))
	if err != nil {
		t.Fatalf("read %s: %v (%s)", filepath.Join(dir, phasesFile), err, regenerateHint)
		return Run{}
	}
	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		t.Fatalf("decode %s: %v", filepath.Join(dir, phasesFile), err)
	}
	return run
}

// MarshalGolden renders v as indented JSON with a trailing newline. HTML
// characters stay literal, so tokens such as <catalog-digest> read as written.
func MarshalGolden(t testing.TB, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatalf("marshal golden: %v", err)
		return nil
	}
	return buf.Bytes()
}

// Compare checks got against the golden file at path. With AICR_UPDATE_GOLDEN=1
// it writes got instead; otherwise a missing or different golden fails the test
// and nothing is written.
func Compare(t testing.TB, path string, got []byte) {
	t.Helper()
	if os.Getenv(updateEnv) == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create %s: %v", filepath.Dir(path), err)
			return
		}
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // goldens are committed, world-readable files
			t.Fatalf("write golden %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Errorf("golden %s: %v; %s", path, err, regenerateHint)
		return
	}
	if !bytes.Equal(got, want) {
		t.Errorf("golden %s differs; if the change is intended, %s and list it under Deltas in docs/contributor/validator.md\n--- got ---\n%s", path, regenerateHint, got)
	}
}

// NormalizeReport replaces a report's timestamps with FixedTime and its test
// durations with 0. A nil report is left alone.
func NormalizeReport(r *ctrf.Report) {
	if r == nil {
		return
	}
	r.Timestamp = FixedTime
	r.Results.Summary.Start = fixedMillis
	r.Results.Summary.Stop = fixedMillis
	for i := range r.Results.Tests {
		r.Results.Tests[i].Duration = 0
	}
}

// CheckScenarioSet fails, naming each scenario, when goldenRoot's subdirectories
// differ from the scenarios pkg/validator recorded.
func CheckScenarioSet(t testing.TB, goldenRoot string) {
	t.Helper()
	checkScenarioSet(t, Dir(), goldenRoot)
}

func checkScenarioSet(t testing.TB, sourceDir, goldenRoot string) {
	t.Helper()
	want := scenariosIn(t, sourceDir)
	entries, err := os.ReadDir(goldenRoot)
	if err != nil {
		t.Errorf("read %s: %v; %s", goldenRoot, err, regenerateHint)
		return
	}
	var got []string
	for _, e := range entries {
		if e.IsDir() {
			got = append(got, e.Name())
		}
	}
	for _, s := range want {
		if !slices.Contains(got, s) {
			t.Errorf("scenario %s has no golden under %s; %s", s, goldenRoot, regenerateHint)
		}
	}
	for _, s := range got {
		if !slices.Contains(want, s) {
			t.Errorf("golden %s under %s matches no scenario in %s; delete it", s, goldenRoot, sourceDir)
		}
	}
}
