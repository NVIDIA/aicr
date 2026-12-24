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

package cncf

import (
	"path/filepath"
	"testing"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/ctrf"
)

// baselineRequirements is the requirements golden of one baseline scenario:
// the aggregate of its combined report and the outcome a non-gating
// (fail-on-error=false) submission run reports.
type baselineRequirements struct {
	Aggregate *Aggregate             `json:"aggregate"`
	Outcome   *baselinetest.RunError `json:"outcome"`
}

// TestBaselineRequirements pins, for every baseline scenario, how the CNCF
// conformance requirements read the run's combined report, as
// aicr validate --cncf-submission aggregates it.
func TestBaselineRequirements(t *testing.T) {
	root := filepath.Join("testdata", "baseline")
	// The checklist follows the snapshot's Kubernetes minor, as
	// WriteCNCFSubmission picks it when no conformance version is named.
	snap, err := snapshotter.LoadFromFile(t.Context(), filepath.Join(baselinetest.Dir(), "snapshot.yaml"))
	if err != nil {
		t.Fatalf("load the baseline snapshot: %v", err)
	}
	server := fingerprint.FromMeasurements(snap.Measurements).K8sVersion.Value
	version, ok := VersionForKubernetes(server)
	if !ok {
		t.Fatalf("no carried CNCF checklist for the baseline snapshot's Kubernetes %s", server)
	}
	for _, scenario := range baselinetest.Scenarios(t) {
		t.Run(scenario, func(t *testing.T) {
			run := baselinetest.Load(t, scenario)
			reports := make([]*ctrf.Report, 0, len(run.Phases))
			for _, p := range run.Phases {
				reports = append(reports, p.Report)
			}
			combined := ctrf.MergeReports("aicr", "0.0.0-baseline", reports)
			baselinetest.NormalizeReport(combined)
			agg, err := AggregateSubmission(version, combined, AggregateOptions{})
			if err != nil {
				t.Fatalf("aggregate: %v", err)
			}
			got := baselineRequirements{Aggregate: agg}
			if outcome := agg.Outcome(combined, false); outcome != nil {
				got.Outcome = &baselinetest.RunError{Code: string(errorstest.ReportedCode(outcome)), Message: outcome.Error()}
			}
			baselinetest.Compare(t, filepath.Join(root, scenario, "requirements.json"), baselinetest.MarshalGolden(t, got))
		})
	}
	baselinetest.CheckScenarioSet(t, root)
}
