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

package constraints

import (
	stderrors "errors"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// TestEvaluate_TopologyManagerPolicy pins what a recipe gate on the kubelet
// Topology Manager policy relies on: a recorded policy compares like any other
// reading, and an unavailable one has no policy key at all, so the gate reports
// NotFound instead of satisfying an inequality such as "!= single-numa-node".
func TestEvaluate_TopologyManagerPolicy(t *testing.T) {
	t.Parallel()

	snapshotWith := func(node map[string]measurement.Reading) *snapshotter.Snapshot {
		return &snapshotter.Snapshot{Measurements: []*measurement.Measurement{{
			Type:     measurement.TypeK8s,
			Subtypes: []measurement.Subtype{{Name: "node", Data: node}},
		}}}
	}
	recorded := snapshotWith(map[string]measurement.Reading{
		"topology-manager-policy": measurement.Str("single-numa-node"),
		"topology-manager-scope":  measurement.Str("container"),
		"topology-manager-source": measurement.Str("noderesourcetopology"),
	})
	unavailable := snapshotWith(map[string]measurement.Reading{
		"topology-manager-source":      measurement.Str("unavailable"),
		"topology-manager-unavailable": measurement.Str("not-found"),
	})
	notSingleNUMA := recipe.Constraint{Name: "K8s.node.topology-manager-policy", Value: "!= single-numa-node"}

	tests := []struct {
		name       string
		constraint recipe.Constraint
		snap       *snapshotter.Snapshot
		wantPassed bool
		wantCode   errors.ErrorCode
	}{
		{name: "recorded policy fails the inequality it matches", constraint: notSingleNUMA, snap: recorded},
		{
			name:       "recorded policy passes an equality",
			constraint: recipe.Constraint{Name: "K8s.node.topology-manager-policy", Value: "== single-numa-node"},
			snap:       recorded,
			wantPassed: true,
		},
		{
			name:       "recorded scope is readable",
			constraint: recipe.Constraint{Name: "K8s.node.topology-manager-scope", Value: "== container"},
			snap:       recorded,
			wantPassed: true,
		},
		{
			name:       "unavailable policy reports NotFound, not a pass",
			constraint: notSingleNUMA,
			snap:       unavailable,
			wantCode:   errors.ErrCodeNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := Evaluate(tt.constraint, tt.snap)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, result.Error, tt.wantCode)
				if result.Passed {
					t.Error("Passed = true for a policy the snapshot does not carry")
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("Evaluate() error = %v", result.Error)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v (actual %q)", result.Passed, tt.wantPassed, result.Actual)
			}
		})
	}
}

func evalSnapshot() *snapshotter.Snapshot {
	return &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			{
				Type: measurement.TypeK8s,
				Subtypes: []measurement.Subtype{
					{
						Name: "server",
						Data: map[string]measurement.Reading{
							"version": measurement.Str("v1.33.5"),
						},
					},
				},
			},
			{
				Type: measurement.TypeOS,
				Subtypes: []measurement.Subtype{
					{
						Name: "release",
						Data: map[string]measurement.Reading{
							"ID": measurement.Str("ubuntu"),
						},
					},
				},
			},
		},
	}
}

// TestEvaluate exercises the package-level Evaluate entry point used by the
// recipe engine's constraint evaluator, pinning the error-code contract the
// fail-closed handling in pkg/recipe depends on (issue #1542, design 5.2):
// ErrCodeNotFound is the graceful-exclusion signal, and every other error
// must keep its own structured code — an ErrCodeInvalidRequest from the
// version parser must not be re-wrapped as ErrCodeInternal.
func TestEvaluate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		constraint recipe.Constraint
		wantPassed bool
		wantCode   errors.ErrorCode // "" means no error expected
	}{
		{
			name:       "satisfied version constraint passes",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.30"},
			wantPassed: true,
		},
		{
			name:       "unsatisfied version constraint fails cleanly",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 99.0"},
			wantPassed: false,
		},
		{
			name:       "missing measurement yields NotFound",
			constraint: recipe.Constraint{Name: "K8s.server.absent", Value: ">= 1.0"},
			wantCode:   errors.ErrCodeNotFound,
		},
		{
			name:       "invalid constraint path yields InvalidRequest",
			constraint: recipe.Constraint{Name: "not-a-path", Value: ">= 1.0"},
			wantCode:   errors.ErrCodeInvalidRequest,
		},
		{
			name:       "empty constraint expression yields InvalidRequest",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ""},
			wantCode:   errors.ErrCodeInvalidRequest,
		},
		{
			name:       "unparseable actual version preserves InvalidRequest",
			constraint: recipe.Constraint{Name: "OS.release.ID", Value: ">= 1.2.3"},
			wantCode:   errors.ErrCodeInvalidRequest,
		},
		// GKE regression: a bare version without the required GKE build suffix
		// must not pass a GKE build-floor constraint. Snapshot has v1.33.5
		// (no -gke suffix); the constraint demands >= 1.33.5-gke.1318000.
		{
			name:       "GKE build floor: bare version fails GKE-suffixed floor",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.33.5-gke.1318000"},
			wantPassed: false,
		},
		// Compound expression: OR clause with per-track GKE floors. The snapshot
		// value (v1.33.5) has no GKE suffix, so it fails both clauses.
		{
			name:       "GKE compound: bare version fails per-track compound floor",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.33.5-gke.1318000 < 1.34.0 || >= 1.35.0-gke.2745000"},
			wantPassed: false,
		},
		// Simple non-GKE constraint still passes — backward compat.
		{
			name:       "simple >= 1.33 still passes without GKE suffix",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.33"},
			wantPassed: true,
		},
		// Backward-compat: a bare (non-GKE) version that numerically satisfies a
		// bare floor still passes. The snapshot has v1.33.5 (no -gke suffix) and
		// the floor is >= 1.33.0 — satisfied via numeric patch comparison alone;
		// the GKE tie-break switch is never reached.
		// The leftIsGKE branch is covered at the unit level in
		// TestCompoundConstraint_Evaluate ("GKE actual passes bare >= constraint").
		{
			name:       "bare actual satisfies bare version floor (numeric comparison only)",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.33.0"},
			wantPassed: true,
		},
	}

	snap := evalSnapshot()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Evaluate(tt.constraint, snap)
			if tt.wantCode == "" {
				if result.Error != nil {
					t.Fatalf("unexpected error: %v", result.Error)
				}
				if result.Passed != tt.wantPassed {
					t.Errorf("Passed = %v, want %v", result.Passed, tt.wantPassed)
				}
				return
			}
			if result.Error == nil {
				t.Fatal("expected error, got nil")
			}
			if errorstest.ReportedCode(result.Error) != tt.wantCode {
				t.Errorf("error code mismatch: want %s, got %v", tt.wantCode, result.Error)
			}
		})
	}
}

// TestEvaluate_ExactStringAlternatives covers `||` between exact strings, the
// form the Mistral gpuStack profile uses on K8s.policy.installedBy. Every
// other `||` in the catalog joins version ranges.
func TestEvaluate_ExactStringAlternatives(t *testing.T) {
	t.Parallel()

	const path = "K8s.policy.installedBy"
	tests := []struct {
		name       string
		value      string
		reading    string
		wantPassed bool
		wantCode   errors.ErrorCode
	}{
		{name: "alternatives accept the first", value: "none || aicr", reading: "none", wantPassed: true},
		{name: "alternatives accept the second", value: "none || aicr", reading: "aicr", wantPassed: true},
		{name: "alternatives reject foreign", value: "none || aicr", reading: "foreign"},
		{name: "alternatives reject unknown", value: "none || aicr", reading: "unknown"},
		{name: "single value accepts itself", value: "foreign", reading: "foreign", wantPassed: true},
		{name: "single value rejects none", value: "foreign", reading: "none"},
		{name: "single value rejects aicr", value: "foreign", reading: "aicr"},
		{name: "single value rejects unknown", value: "foreign", reading: "unknown"},
		{name: "missing reading yields NotFound", value: "none || aicr", wantCode: errors.ErrCodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			snap := evalSnapshot()
			if tt.reading != "" {
				snap.Measurements[0].Subtypes = append(snap.Measurements[0].Subtypes, measurement.Subtype{
					Name: "policy",
					Data: map[string]measurement.Reading{"installedBy": measurement.Str(tt.reading)},
				})
			}
			result := Evaluate(recipe.Constraint{Name: path, Value: tt.value}, snap)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, result.Error, tt.wantCode)
				return
			}
			if result.Error != nil {
				t.Fatalf("unexpected error: %v", result.Error)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v", result.Passed, tt.wantPassed)
			}
		})
	}
}

// TestEvaluate_SystemDUnitPath closes the loop on the SystemD split rule at
// the level the defect actually bites.
//
// pkg/measurement proves parse, validate, and extract agree. This proves the
// consequence: a correctly spelled SystemD constraint now EVALUATES, rather
// than returning ErrCodeNotFound. That distinction is the whole issue —
// evaluateOverlayConstraints reads NotFound as "reading absent from this
// snapshot" and silently excludes the overlay, so a path that cannot resolve
// produces a recipe that quietly skipped its gate (#1783).
//
// Both directions are asserted: a satisfied constraint passes with the actual
// reading, and an unsatisfied one fails CLEANLY (Passed=false, Error=nil)
// rather than erroring — a clean failure is a real signal, a NotFound is not.
func TestEvaluate_SystemDUnitPath(t *testing.T) {
	t.Parallel()

	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			{
				Type: measurement.TypeSystemD,
				Subtypes: []measurement.Subtype{
					{
						Name: "containerd.service",
						Data: map[string]measurement.Reading{
							"ActiveState": measurement.Str("active"),
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name       string
		constraint recipe.Constraint
		wantPassed bool
		wantActual string
	}{
		{
			name:       "satisfied unit property passes",
			constraint: recipe.Constraint{Name: "SystemD.containerd.service.ActiveState", Value: "active"},
			wantPassed: true,
			wantActual: "active",
		},
		{
			name:       "unsatisfied unit property fails cleanly, not NotFound",
			constraint: recipe.Constraint{Name: "SystemD.containerd.service.ActiveState", Value: "inactive"},
			wantPassed: false,
			wantActual: "active",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := Evaluate(tt.constraint, snap)
			if result.Error != nil {
				t.Fatalf("Evaluate() error = %v; a resolvable SystemD path must not degrade to an error",
					result.Error)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v", result.Passed, tt.wantPassed)
			}
			if result.Actual != tt.wantActual {
				t.Errorf("Actual = %q, want %q", result.Actual, tt.wantActual)
			}
		})
	}
}

// TestEvaluate_NilSnapshot pins both halves of the nil-snapshot contract.
//
// Path.Extract takes []*measurement.Measurement rather than a *Snapshot
// (issue #1783), so the guard that used to live inside ExtractValue now sits in
// Evaluate — without it, snap.Measurements panics.
//
// The two codes below are deliberately different and must stay that way. The
// node-set form handles a nil snapshot in findTopologySubtypes and reports
// NotFound; the scalar path reports InvalidRequest. pkg/recipe's
// evaluateOverlayConstraints branches on exactly that distinction — NotFound is
// graceful exclusion, anything else fails resolution closed — so hoisting a
// single guard to the top of Evaluate would silently convert an excluded
// overlay into a failed resolve.
func TestEvaluate_NilSnapshot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		constraint recipe.Constraint
		wantCode   errors.ErrorCode
	}{
		{
			name:       "scalar path yields InvalidRequest",
			constraint: recipe.Constraint{Name: "K8s.server.version", Value: ">= 1.30"},
			wantCode:   errors.ErrCodeInvalidRequest,
		},
		{
			name:       "node-set path yields NotFound",
			constraint: recipe.Constraint{Name: GPUNodesLabelConstraintName, Value: "!nvidia.com/gpu.present"},
			wantCode:   errors.ErrCodeNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Must not panic.
			result := Evaluate(tt.constraint, nil)
			if result.Error == nil {
				t.Fatal("expected error, got nil")
			}
			if errorstest.ReportedCode(result.Error) != tt.wantCode {
				t.Errorf("error code mismatch: want %s, got %v", tt.wantCode, result.Error)
			}
			if result.Passed {
				t.Error("Passed = true on a nil snapshot, want false")
			}
		})
	}
}

// TestEvaluate_ItemPredicateCodes pins the codes Evaluate reports for an item
// predicate. A predicate that matches no entry is a missing reading and stays
// ErrCodeNotFound. A predicate that matches several entries is an authoring
// error (ErrCodeConflict) and must not carry NotFound anywhere in its chain:
// pkg/recipe tests the whole chain for NotFound and silently excludes the
// overlay when it finds one.
func TestEvaluate_ItemPredicateCodes(t *testing.T) {
	t.Parallel()

	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			{
				Type: measurement.TypeNetworkTopology,
				Subtypes: []measurement.Subtype{
					{
						Name: "pfs",
						Items: []measurement.ItemEntry{
							{Data: map[string]measurement.Reading{"rail": measurement.Int(3), "pciAddress": measurement.Str("0000:0c:00.0")}},
							{Data: map[string]measurement.Reading{"rail": measurement.Int(3), "pciAddress": measurement.Str("0000:0d:00.0")}},
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name         string
		constraint   recipe.Constraint
		wantCode     errors.ErrorCode
		wantNotFound bool
	}{
		{
			name:         "predicate matching no item yields NotFound",
			constraint:   recipe.Constraint{Name: "NetworkTopology.pfs[rail=7].pciAddress", Value: "0000:0c:00.0"},
			wantCode:     errors.ErrCodeNotFound,
			wantNotFound: true,
		},
		{
			name:       "predicate matching several items yields Conflict",
			constraint: recipe.Constraint{Name: "NetworkTopology.pfs[rail=3].pciAddress", Value: "0000:0c:00.0"},
			wantCode:   errors.ErrCodeConflict,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := Evaluate(tt.constraint, snap)
			if result.Error == nil {
				t.Fatal("expected error, got nil")
			}
			if result.Passed {
				t.Error("Passed = true, want false")
			}
			errorstest.WantReportedCode(t, result.Error, tt.wantCode)
			notFound := stderrors.Is(result.Error, errors.New(errors.ErrCodeNotFound, ""))
			if notFound != tt.wantNotFound {
				t.Errorf("errors.Is(err, NotFound) = %v, want %v: %v", notFound, tt.wantNotFound, result.Error)
			}
		})
	}
}
