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

package validator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/baselinetest"
	v1 "aicr.run/pkg/validator/v1"
)

// baselineVersion is the aicr version the baseline's scenarios run as.
const baselineVersion = "0.0.0-baseline"

// catalogDigestToken replaces the recipe catalog's digest in the baseline's
// reports: it changes with every catalog edit, validation-related or not.
const catalogDigestToken = "<catalog-digest>"

// baselineScenario is one entry of testdata/baseline/scenarios.yaml.
type baselineScenario struct {
	Name       string                  `json:"name"`
	FailFast   bool                    `json:"failFast,omitempty"`
	NoCluster  bool                    `json:"noCluster,omitempty"`
	SkipChecks []string                `json:"skipChecks,omitempty"`
	Outcomes   map[string]checkOutcome `json:"outcomes,omitempty"`
}

func loadBaselineScenarios(t *testing.T) []baselineScenario {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(baselinetest.Dir(), "scenarios.yaml"))
	if err != nil {
		t.Fatalf("read scenarios: %v", err)
	}
	var doc struct {
		Scenarios []baselineScenario `json:"scenarios"`
	}
	if err := yaml.UnmarshalStrict(data, &doc); err != nil {
		t.Fatalf("decode scenarios: %v", err)
	}
	return doc.Scenarios
}

// validateBaselineScenario rejects a scenario that would silently test less
// than it says: an outcome or skip for a check the frozen recipe does not
// declare (it would fall back to a pass), and a Never outcome that nothing
// cancels (the run would wait out the orchestrator's envelope).
func validateBaselineScenario(sc baselineScenario, declared map[string]bool) error {
	for check, o := range sc.Outcomes {
		if !declared[check] {
			return fmt.Errorf("scenario %s: outcome for %s, which the frozen recipe does not declare", sc.Name, check)
		}
		if o.Never && !o.CancelOnStart {
			return fmt.Errorf("scenario %s: %s never ends and nothing cancels the run", sc.Name, check)
		}
	}
	for _, check := range sc.SkipChecks {
		if !declared[check] {
			return fmt.Errorf("scenario %s: skips %s, which the frozen recipe does not declare", sc.Name, check)
		}
	}
	return nil
}

// declaredBaselineChecks returns every check the validation input declares.
func declaredBaselineChecks(input *v1.ValidationInput) map[string]bool {
	declared := map[string]bool{}
	for _, phase := range []*v1.ValidationPhase{input.Config.Deployment, input.Config.Conformance, input.Config.Performance} {
		if phase == nil {
			continue
		}
		for _, check := range phase.Checks {
			declared[check] = true
		}
	}
	return declared
}

// baselineSnapshot satisfies the frozen recipe's readiness constraints.
func baselineSnapshot() *snapshotter.Snapshot {
	fixed, err := time.Parse(time.RFC3339, baselinetest.FixedTime)
	if err != nil {
		panic(err)
	}
	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").SetString("version", "v1.37.0")).
				Build(),
			measurement.NewMeasurement(measurement.TypeOS).
				WithSubtypeBuilder(measurement.NewSubtypeBuilder("release").
					SetString("ID", "ubuntu").SetString("VERSION_ID", "24.04")).
				WithSubtypeBuilder(measurement.NewSubtypeBuilder("sysctl").
					SetString("/proc/sys/kernel/osrelease", "6.8.0-1015-aws")).
				Build(),
		},
	}
	snap.InitWithTime(header.KindSnapshot, snapshotter.FullAPIVersion, baselineVersion, fixed)
	return snap
}

// runBaselineScenario runs one scenario as aicr validate would on a live
// cluster, against the fake cluster baselineClient builds, and returns its
// normalized outcome.
func runBaselineScenario(t *testing.T, sc baselineScenario) baselinetest.Run {
	t.Helper()
	// The catalog applies these overrides to every image the reports record.
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	rec, err := recipe.LoadFromFileWithProvider(ctx, baselinetest.RecipePath(), "", baselineVersion, nil)
	if err != nil {
		t.Fatalf("load the frozen recipe: %v", err)
	}
	input, err := v1.ToValidationInputWithContext(ctx, rec)
	if err != nil {
		t.Fatalf("validation input: %v", err)
	}
	if err = validateBaselineScenario(sc, declaredBaselineChecks(input)); err != nil {
		t.Fatal(err)
	}
	v := New(
		WithVersion(baselineVersion),
		WithRunID("baseline"),
		WithFailFast(sc.FailFast),
		WithSkipChecks(sc.SkipChecks...),
		WithNoCluster(sc.NoCluster),
		WithDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ".")),
		// A named kubeconfig routes the client through kubeClientFactory, so
		// the run can never reach the ambient cluster.
		WithKubeconfig("in-memory"),
	)
	cs := baselineClient(t, sc.Outcomes, cancel)
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

	results, err := v.ValidatePhases(ctx, PhaseOrder, input, baselineSnapshot())

	run := baselinetest.Run{}
	for _, r := range results {
		baselinetest.NormalizeReport(r.Report)
		if env := r.Report.Results.Environment; env != nil && env.Extra != nil && env.Extra.Catalog != nil {
			env.Extra.Catalog.Digest = catalogDigestToken
		}
		run.Phases = append(run.Phases, baselinetest.Phase{Phase: string(r.Phase), Status: r.Status, Report: r.Report})
	}
	if err != nil {
		run.Error = &baselinetest.RunError{Code: string(errorstest.ReportedCode(err)), Message: err.Error()}
	}
	return run
}

// TestBaselineScenarios pins each scenario's phase results: the per-check CTRF
// results, extras, skip codes and phase status today's code produces.
func TestBaselineScenarios(t *testing.T) {
	writeBaselineSnapshot(t)
	scenarios := loadBaselineScenarios(t)
	for _, sc := range scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			start := time.Now()
			run := runBaselineScenario(t, sc)
			if time.Since(start) > 30*time.Second {
				t.Errorf("scenario took %s, want under 30s", time.Since(start))
			}
			baselinetest.Compare(t, filepath.Join(baselinetest.Dir(), sc.Name, "phases.json"), baselinetest.MarshalGolden(t, run))
		})
	}
	if os.Getenv("AICR_UPDATE_GOLDEN") == "1" {
		return
	}
	// A scenario renamed or removed in scenarios.yaml must not leave a
	// phases.json that downstream packages keep pinning.
	var defined []string
	for _, sc := range scenarios {
		defined = append(defined, sc.Name)
	}
	slices.Sort(defined)
	if committed := baselinetest.Scenarios(t); !slices.Equal(defined, committed) {
		t.Errorf("scenarios.yaml defines %v but testdata/baseline holds phases.json for %v; delete the stale directories", defined, committed)
	}
}

// TestBaselineScenariosAreDeterministic guards against goldens that move
// between runs.
func TestBaselineScenariosAreDeterministic(t *testing.T) {
	for _, sc := range loadBaselineScenarios(t) {
		first := baselinetest.MarshalGolden(t, runBaselineScenario(t, sc))
		second := baselinetest.MarshalGolden(t, runBaselineScenario(t, sc))
		if !bytes.Equal(first, second) {
			t.Errorf("scenario %s differs between two runs", sc.Name)
		}
	}
}

// writeBaselineSnapshot pins the snapshot the scenarios ran against, so the
// evidence goldens downstream build from the same one.
func writeBaselineSnapshot(t *testing.T) {
	t.Helper()
	data, err := serializer.MarshalYAMLDeterministic(baselineSnapshot())
	if err != nil {
		t.Fatalf("marshal the baseline snapshot: %v", err)
	}
	baselinetest.Compare(t, filepath.Join(baselinetest.Dir(), "snapshot.yaml"), data)
}

func TestBaselineScenarioValidation(t *testing.T) {
	declared := map[string]bool{"operator-health": true}
	tests := []struct {
		name    string
		sc      baselineScenario
		wantErr bool
	}{
		{"declared check", baselineScenario{Name: "ok", Outcomes: map[string]checkOutcome{"operator-health": {Exit: 1}}}, false},
		{"undeclared check", baselineScenario{Name: "renamed", Outcomes: map[string]checkOutcome{"gone": {Exit: 1}}}, true},
		{"never without cancel", baselineScenario{Name: "hang", Outcomes: map[string]checkOutcome{"operator-health": {Never: true}}}, true},
		{"never with cancel", baselineScenario{Name: "cancel", Outcomes: map[string]checkOutcome{"operator-health": {Never: true, CancelOnStart: true}}}, false},
		{"undeclared skip check", baselineScenario{Name: "skip", SkipChecks: []string{"gone"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateBaselineScenario(tt.sc, declared); (err != nil) != tt.wantErr {
				t.Errorf("validateBaselineScenario() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestBaselineScenariosIgnoreImageOverrides keeps the goldens independent of a
// developer's validator image overrides, which the catalog applies to every
// image the reports record.
func TestBaselineScenariosIgnoreImageOverrides(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "registry.example.com/mirror")
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "v9.9.9")
	for _, sc := range loadBaselineScenarios(t) {
		if sc.Name != "all-pass" {
			continue
		}
		got := baselinetest.MarshalGolden(t, runBaselineScenario(t, sc))
		want := baselinetest.MarshalGolden(t, baselinetest.Load(t, sc.Name))
		if !bytes.Equal(got, want) {
			t.Errorf("image overrides changed the %s golden", sc.Name)
		}
	}
}
