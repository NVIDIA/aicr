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
	"os"
	"path/filepath"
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
	"aicr.run/pkg/validator/catalog"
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

// baselineSnapshot satisfies the frozen recipe's readiness constraints.
func baselineSnapshot() *snapshotter.Snapshot {
	fixed, err := time.Parse(time.RFC3339, baselinetest.FixedTime)
	if err != nil {
		panic(err)
	}
	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").SetString("version", "v1.34.0")).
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
	v := New(
		WithVersion(baselineVersion),
		WithRunID("baseline"),
		WithFailFast(sc.FailFast),
		WithSkipChecks(sc.SkipChecks...),
		WithNoCluster(sc.NoCluster),
		WithDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ".")),
	)

	var results []*PhaseResult
	if sc.NoCluster {
		results, err = v.ValidatePhases(ctx, PhaseOrder, input, baselineSnapshot())
	} else {
		results, err = v.runBaselineLive(ctx, t, input, baselineClient(t, sc.Outcomes, cancel))
	}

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

// runBaselineLive is ValidatePhases' live path (validator.go, from the
// benchmark runtime ref through runPhases) with the fake cluster in place of
// prepareCluster's: no namespace, RBAC or informers.
func (v *Validator) runBaselineLive(ctx context.Context, t *testing.T, input *v1.ValidationInput, cs kubernetes.Interface) ([]*PhaseResult, error) {
	t.Helper()
	if err := v.resolveBenchmarkRuntimeRef(ctx, input); err != nil {
		return nil, err
	}
	if err := checkReadiness(input, baselineSnapshot()); err != nil {
		return nil, err
	}
	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		t.Fatalf("load the validator catalog: %v", err)
	}
	if err = v.preflightDeclaredChecks(cat, PhaseOrder, input); err != nil {
		return nil, err
	}
	if err = v.preflightSkipChecks(cat, PhaseOrder, input); err != nil {
		return nil, err
	}
	if err = v.preflightForwardedEnv(cat, PhaseOrder, input); err != nil {
		return nil, err
	}
	selected := v.selectedCatalog()
	if err = v.deriveCatalogInputs(ctx, cat, PhaseOrder, input); err != nil {
		return nil, err
	}
	selected = selected.forInput(input)
	return v.runPhases(ctx, func(phase Phase) (*PhaseResult, error) {
		return v.runPhase(ctx, cs, nil, cat, selected, phase, input)
	}, cat, PhaseOrder)
}

// TestBaselineScenarios pins each scenario's phase results: the per-check CTRF
// results, extras, skip codes and phase status today's code produces.
func TestBaselineScenarios(t *testing.T) {
	writeBaselineSnapshot(t)
	for _, sc := range loadBaselineScenarios(t) {
		t.Run(sc.Name, func(t *testing.T) {
			start := time.Now()
			run := runBaselineScenario(t, sc)
			if time.Since(start) > 30*time.Second {
				t.Errorf("scenario took %s, want under 30s", time.Since(start))
			}
			baselinetest.Compare(t, filepath.Join(baselinetest.Dir(), sc.Name, "phases.json"), baselinetest.MarshalGolden(t, run))
		})
	}
}

// TestBaselineScenariosAreDeterministic guards against goldens that move
// between runs.
func TestBaselineScenariosAreDeterministic(t *testing.T) {
	for _, sc := range loadBaselineScenarios(t) {
		if sc.Name != "all-pass" && sc.Name != "self-skip-reason" {
			continue
		}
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
