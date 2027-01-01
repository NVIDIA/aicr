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

package recipe_test

import (
	"context"
	stderrors "errors"
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/constraints"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// probeSnapshotFor builds a snapshot of the readings the stock constraints
// use. An empty osVersion leaves the OS measurement out.
func probeSnapshotFor(k8sVersion, osVersion, kernel string) *snapshotter.Snapshot {
	snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{
		measurement.NewMeasurement(measurement.TypeK8s).WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("server").SetString("version", k8sVersion)).Build(),
	}}
	if osVersion != "" {
		snap.Measurements = append(snap.Measurements, measurement.NewMeasurement(measurement.TypeOS).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("release").
				SetString("ID", "ubuntu").SetString("VERSION_ID", osVersion)).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("sysctl").
				SetString("/proc/sys/kernel/osrelease", kernel)).
			Build())
	}
	return snap
}

// withAKSDriver adds the AKS pool reading that the gpuStack values test.
func withAKSDriver(snap *snapshotter.Snapshot, mode string) *snapshotter.Snapshot {
	snap.Measurements[0].Subtypes = append(snap.Measurements[0].Subtypes,
		measurement.NewSubtypeBuilder("aks-gpu-pools").SetString("gpu-driver", mode).Build())
	return snap
}

// withTruncatedGKENodes adds a GPU-node list cut short by --max-nodes-per-entry,
// which GKE's gpuStack constraint refuses to evaluate.
func withTruncatedGKENodes(snap *snapshotter.Snapshot) *snapshotter.Snapshot {
	snap.Measurements[0].Subtypes = append(snap.Measurements[0].Subtypes,
		measurement.NewSubtypeBuilder("node").SetString("provider", "gke").Build())
	snap.Measurements = append(snap.Measurements, measurement.NewMeasurement(measurement.TypeNodeTopology).
		WithSubtypeBuilder(measurement.NewSubtypeBuilder("label").
			SetString("cloud.google.com/gke-accelerator", "nvidia-h100-80gb|gpu-a (+3 more)")).Build())
	return snap
}

// withGKENodes adds a topology in which each GPU node carries the given label.
// An empty gpuNodes describes a cluster whose GPU pool does not exist yet.
func withGKENodes(snap *snapshotter.Snapshot, gpuNodes, labeled string) *snapshotter.Snapshot {
	snap.Measurements[0].Subtypes = append(snap.Measurements[0].Subtypes,
		measurement.NewSubtypeBuilder("node").SetString("provider", "gke").Build())
	labels := measurement.NewSubtypeBuilder("label").SetString("kubernetes.io/os", "linux|cpu-a")
	if gpuNodes != "" {
		labels.SetString("cloud.google.com/gke-accelerator", "nvidia-h100-80gb|"+gpuNodes)
	}
	if labeled != "" {
		labels.SetString("gke-no-default-nvidia-gpu-device-plugin", "true|"+labeled)
	}
	snap.Measurements = append(snap.Measurements,
		measurement.NewMeasurement(measurement.TypeNodeTopology).WithSubtypeBuilder(labels).Build())
	return snap
}

func buildAgainst(criteria recipe.Criteria, snap *snapshotter.Snapshot, profile string) error {
	_, err := recipe.NewBuilder().BuildFromCriteriaWithEvaluatorAndProfile(context.Background(), &criteria,
		func(c recipe.Constraint) recipe.ConstraintEvalResult {
			v := constraints.Evaluate(c, snap)
			return recipe.ConstraintEvalResult{Passed: v.Passed, Actual: v.Actual, Error: v.Error}
		}, profile)
	return err
}

// uncoveredEntries returns the structured details of a coverage error.
func uncoveredEntries(t *testing.T, err error) []map[string]any {
	t.Helper()
	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("error = %v, want a StructuredError", err)
	}
	entries, _ := se.Context["uncovered"].([]map[string]any)
	return entries
}

// TestSnapshotExclusionMessage reproduces issue #4746 on the stock catalog:
// the catalog has kubeflow, kueue, runai and slurm recipes for these criteria,
// and the snapshot excludes them all.
func TestSnapshotExclusionMessage(t *testing.T) {
	eksTraining := recipe.Criteria{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100,
		Intent: recipe.CriteriaIntentTraining, OS: recipe.CriteriaOSUbuntu}
	withKubeflow := eksTraining
	withKubeflow.Platform = recipe.CriteriaPlatformKubeflow
	noIntent := eksTraining
	noIntent.Intent = ""
	noService := recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorH100, OS: recipe.CriteriaOSUbuntu}
	gkeNoOS := recipe.Criteria{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100,
		Intent: recipe.CriteriaIntentTraining}
	aksTraining := eksTraining
	aksTraining.Service = recipe.CriteriaServiceAKS
	k0s := recipe.Criteria{Service: "k0s", Accelerator: "h200"}
	rhel := eksTraining
	rhel.OS = recipe.CriteriaOSRHEL

	gkeKubeflow := recipe.Criteria{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100,
		Platform: recipe.CriteriaPlatformKubeflow}

	const oldRelease = "OS.release.VERSION_ID (requires 24.04, snapshot has 22.04)"
	const oldKernel = "OS.sysctl./proc/sys/kernel/osrelease (requires >= 6.8, snapshot has 5.15.0-1015-aws)"
	ubuntu2204 := probeSnapshotFor("v1.35.0", "22.04", "5.15.0-1015-aws")
	noOSData := probeSnapshotFor("v1.35.0", "", "")
	const excluded = "are excluded by constraints the snapshot does not meet"

	tests := []struct {
		name     string
		criteria recipe.Criteria
		snap     *snapshotter.Snapshot
		want     []string
		wantNot  []string
	}{
		{"wrong OS release", eksTraining, ubuntu2204, []string{excluded, oldRelease, oldKernel},
			[]string{"requires platform", "valid:"}},
		{"wrong OS release, platform stated", withKubeflow, ubuntu2204, []string{excluded, oldRelease, oldKernel}, nil},
		{"no OS data", eksTraining, noOSData, []string{excluded,
			"OS.release.ID (requires ubuntu, snapshot has no value)",
			"OS.release.VERSION_ID (requires 24.04, snapshot has no value)"},
			[]string{"requires platform", "valid:"}},
		{"overlay's own constraint fails", eksTraining, probeSnapshotFor("v1.30.0", "24.04", "6.8.0"),
			[]string{excluded, "K8s.server.version (requires ", "snapshot has v1.30.0)"}, []string{"requires platform"}},
		{"overlay and mixin constraints both fail", eksTraining, probeSnapshotFor("v1.30.0", "22.04", "5.15.0-1015-aws"),
			[]string{excluded, "snapshot has v1.30.0)", oldRelease, oldKernel}, []string{"requires platform", ">= 1.35"}},
		{"no GPU node", gkeKubeflow, withGKENodes(probeSnapshotFor("v1.35.0", "", ""), "", ""),
			[]string{excluded, "NodeTopology.gpu-nodes.label (requires !gke-no-default-nvidia-gpu-device-plugin, " +
				"GPU-node universe is empty. No node in the snapshot carries cloud.google.com/gke-accelerator"},
			[]string{"NOT_FOUND", "snapshot has GPU-node"}},
		{"GPU node with the wrong label", gkeKubeflow,
			withGKENodes(probeSnapshotFor("v1.35.0", "", ""), "gpu-a,gpu-b", "gpu-a"),
			[]string{excluded, "NodeTopology.gpu-nodes.label (requires !gke-no-default-nvidia-gpu-device-plugin, " +
				"1 of 2 GPU node(s) do not match"}, []string{"snapshot has 1 of"}},
		{"incomplete criteria with an excluded match", noIntent, ubuntu2204, []string{excluded, oldRelease},
			[]string{"requires intent"}},
		{"incomplete criteria without a match", noService, ubuntu2204, []string{excluded, oldRelease},
			[]string{"requires additional criteria"}},
		{"OS unstated and unreadable", gkeNoOS, noOSData,
			[]string{excluded, "snapshot carries no NodeTopology label readings"}, []string{"requires os"}},
		// AKS declares a profile, whose loss is reported before coverage is.
		{"wrong OS release, profile declared", aksTraining, ubuntu2204, []string{oldRelease, oldKernel}, nil},
		{"no OS data, profile declared", aksTraining, noOSData,
			[]string{"OS.release.VERSION_ID (requires 24.04, snapshot has no value)"}, []string{"NOT_FOUND"}},
		{"completion that needs an excluded OS", k0s, probeSnapshotFor("v1.33.0", "22.04", "5.15.0"),
			[]string{excluded, "K8s.server.version (requires "}, []string{"requires intent", "valid:"}},
		{"incomplete criteria the snapshot can complete", noService, probeSnapshotFor("v1.35.0", "24.04", "6.8.0"),
			[]string{"requires additional criteria", "(service=eks)"}, []string{excluded, "(service=aks)"}},
		{"absent from the catalog", rhel, ubuntu2204, []string{"no recipe provides os 'rhel'"}, []string{excluded}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := buildAgainst(tt.criteria, tt.snap, "")
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if err == nil {
				return
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			for _, unwanted := range tt.wantNot {
				if strings.Contains(err.Error(), unwanted) {
					t.Errorf("error %q contains %q", err, unwanted)
				}
			}
			if again := buildAgainst(tt.criteria, tt.snap, ""); again.Error() != err.Error() {
				t.Errorf("message is not deterministic:\n%s\n%s", err, again)
			}
		})
	}
}

// TestSnapshotProfileMessage covers failures that come from the profile rather
// than from the recipe's own constraints.
func TestSnapshotProfileMessage(t *testing.T) {
	h100 := recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorH100, OS: recipe.CriteriaOSUbuntu}
	gke := recipe.Criteria{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100,
		Intent: recipe.CriteriaIntentTraining}
	ubuntu := func() *snapshotter.Snapshot { return probeSnapshotFor("v1.35.0", "24.04", "6.8.0") }
	tests := []struct {
		name     string
		criteria recipe.Criteria
		snap     *snapshotter.Snapshot
		profile  string
		want     string
		wantNot  string
	}{
		{"services without the profile are not suggested", h100, withAKSDriver(ubuntu(), "None"), "gpuStack=azure-managed",
			"K8s.aks-gpu-pools.gpu-driver (requires Install, snapshot has None)", "requires service"},
		{"the service with the profile is suggested", h100, withAKSDriver(ubuntu(), "Install"), "gpuStack=azure-managed",
			"(valid: aks)", "eks"},
		{"no service has the value", h100, ubuntu(), "gpuStack=nonexistent",
			"cannot use the requested profile: ", "constraints the snapshot does not meet"},
		{"a constraint cannot be evaluated", gke, withTruncatedGKENodes(probeSnapshotFor("v1.35.0", "", "")), "",
			"regenerate the snapshot without --max-nodes-per-entry", "constraints the snapshot does not meet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := buildAgainst(tt.criteria, tt.snap, tt.profile)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
			if err != nil && strings.Contains(err.Error(), tt.wantNot) {
				t.Errorf("error %q contains %q", err, tt.wantNot)
			}
		})
	}
}

// TestSnapshotCompletionsResolve holds the probe to the resolver it predicts:
// a completion suggested for a stock H100 coordinate resolves against the same
// snapshot whenever the catalog alone resolves it, and one left out does not
// resolve.
func TestSnapshotCompletionsResolve(t *testing.T) {
	type input struct {
		snap    *snapshotter.Snapshot
		profile string
	}
	ubuntu := func() *snapshotter.Snapshot { return probeSnapshotFor("v1.35.0", "24.04", "6.8.0") }
	snapshots := map[string]input{
		"ubuntu 24.04":              {ubuntu(), ""},
		"ubuntu 22.04":              {probeSnapshotFor("v1.35.0", "22.04", "5.15.0"), ""},
		"no OS data":                {probeSnapshotFor("v1.35.0", "", ""), ""},
		"old K8s":                   {probeSnapshotFor("v1.33.0", "24.04", "6.8.0"), ""},
		"truncated node list":       {withTruncatedGKENodes(ubuntu()), ""},
		"profile passes":            {withAKSDriver(ubuntu(), "Install"), "gpuStack=azure-managed"},
		"profile fails":             {withAKSDriver(ubuntu(), "None"), "gpuStack=azure-managed"},
		"profile on two services":   {withAKSDriver(ubuntu(), "None"), "gpuStack=operator-managed"},
		"profile value not offered": {ubuntu(), "gpuStack=nonexistent"},
	}
	var queries []recipe.Criteria //nolint:prealloc // the count follows from the loops below
	for _, service := range []recipe.CriteriaServiceType{"", "eks", "gke", "aks", "oke", "kind", "bcm", "cks"} {
		for _, os := range []recipe.CriteriaOSType{"", "ubuntu"} {
			for _, platform := range []recipe.CriteriaPlatformType{"", "kubeflow", "dynamo"} {
				queries = append(queries, recipe.Criteria{Service: service, OS: os, Platform: platform,
					Accelerator: recipe.CriteriaAcceleratorH100})
			}
		}
	}
	complete := func(c recipe.Criteria, tuple map[string]string) recipe.Criteria {
		for name, value := range tuple {
			switch recipe.CriteriaField(name) {
			case recipe.FieldService:
				c.Service = recipe.CriteriaServiceType(value)
			case recipe.FieldAccelerator:
				c.Accelerator = recipe.CriteriaAcceleratorType(value)
			case recipe.FieldIntent:
				c.Intent = recipe.CriteriaIntentType(value)
			case recipe.FieldOS:
				c.OS = recipe.CriteriaOSType(value)
			case recipe.FieldPlatform:
				c.Platform = recipe.CriteriaPlatformType(value)
			}
		}
		return c
	}

	for name, in := range snapshots {
		t.Run(name, func(t *testing.T) {
			kept, dropped := 0, 0
			for _, query := range queries {
				err := buildAgainst(query, in.snap, in.profile)
				if err == nil {
					continue
				}
				suggested := map[string][]map[string]string{}
				for _, entry := range uncoveredEntries(t, err) {
					tuples := entry["validCompletions"].([]map[string]string)
					suggested[entry["dimension"].(string)] = tuples
					for _, tuple := range tuples {
						completed := complete(query, tuple)
						if _, partial := recipe.NewBuilder().BuildFromCriteria(context.Background(), &completed); partial != nil {
							continue
						}
						kept++
						if tupleErr := buildAgainst(completed, in.snap, in.profile); tupleErr != nil {
							t.Errorf("%s: suggested %v does not resolve: %v", query.String(), tuple, tupleErr)
						}
					}
				}
				_, catalogErr := recipe.NewBuilder().BuildFromCriteria(context.Background(), &query)
				if catalogErr == nil {
					continue
				}
				for _, entry := range uncoveredEntries(t, catalogErr) {
					for _, tuple := range entry["validCompletions"].([]map[string]string) {
						listed := false
						for _, s := range suggested[entry["dimension"].(string)] {
							listed = listed || reflect.DeepEqual(s, tuple)
						}
						if listed {
							continue
						}
						dropped++
						if buildAgainst(complete(query, tuple), in.snap, in.profile) == nil {
							t.Errorf("%s: %v resolves but is not suggested", query.String(), tuple)
						}
					}
				}
			}
			t.Logf("checked %d suggested and %d withheld completions", kept, dropped)
			if kept+dropped == 0 {
				t.Error("no completions checked")
			}
		})
	}
}
