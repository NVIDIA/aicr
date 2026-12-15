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

package v1

import (
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestScaleRunnerFor(t *testing.T) {
	tests := []struct {
		name string
		typ  string
		want bool
	}{
		{"the kube-burner runner", ScaleRunnerKubeBurner, true},
		{"an unknown runner", "locust", false},
		{"the empty type", "", false},
		{"a case variant is not the same runner", "Kube-Burner", false},
		{"a padded type is not the same runner", " kube-burner", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, ok := ScaleRunnerFor(tt.typ)
			if ok != tt.want {
				t.Fatalf("ScaleRunnerFor(%q) ok = %v, want %v", tt.typ, ok, tt.want)
			}
			if !ok {
				if spec != (ScaleRunnerSpec{}) {
					t.Errorf("ScaleRunnerFor(%q) = %+v, want the zero spec", tt.typ, spec)
				}
				return
			}
			if spec.Type != tt.typ {
				t.Errorf("spec.Type = %q, want %q", spec.Type, tt.typ)
			}
			if spec.Image == "" {
				t.Error("spec.Image is empty")
			}
			if spec.InterpretationVersion < 1 {
				t.Errorf("spec.InterpretationVersion = %d, want at least 1", spec.InterpretationVersion)
			}
		})
	}
}

func TestScaleRunnerTypes(t *testing.T) {
	got := ScaleRunnerTypes()
	if !reflect.DeepEqual(got, []string{ScaleRunnerKubeBurner}) {
		t.Fatalf("ScaleRunnerTypes() = %v, want [%s]", got, ScaleRunnerKubeBurner)
	}
	for _, typ := range got {
		if _, ok := ScaleRunnerFor(typ); !ok {
			t.Errorf("ScaleRunnerTypes() lists %q, which ScaleRunnerFor does not resolve", typ)
		}
	}
}

// TestScaleRunnerImagesStayUnderTheValidatorRepo keeps the table from naming
// an image outside the repository whose tag conventions AICR's own workflows
// enforce. The prefix is restated rather than imported because
// pkg/validator/catalog imports this package.
func TestScaleRunnerImagesStayUnderTheValidatorRepo(t *testing.T) {
	const trusted = "ghcr.io/nvidia/aicr-validators/"
	for _, typ := range ScaleRunnerTypes() {
		spec, _ := ScaleRunnerFor(typ)
		if !strings.HasPrefix(spec.Image, trusted) {
			t.Errorf("runner %q image %q is not under %q", typ, spec.Image, trusted)
		}
	}
}

// TestScaleRunnerTableIsNotMutatedByCallers guards the exported accessor
// against handing out a reference a caller could edit.
func TestScaleRunnerTableIsNotMutatedByCallers(t *testing.T) {
	spec, ok := ScaleRunnerFor(ScaleRunnerKubeBurner)
	if !ok {
		t.Fatal("ScaleRunnerFor(kube-burner) = false")
	}
	spec.Image = "example.com/evil:latest"
	fresh, _ := ScaleRunnerFor(ScaleRunnerKubeBurner)
	if fresh.Image == "example.com/evil:latest" {
		t.Error("ScaleRunnerFor returns a mutable reference to the dispatch table")
	}
}

func TestParseScaleTarget(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		want    ScaleTarget
		wantErr string
	}{
		{"deployment", "component:nfd/Deployment/nfd-master",
			ScaleTarget{ComponentRef: "nfd", Kind: ScaleTargetDeployment, Name: "nfd-master"}, ""},
		{"statefulset", "component:a/StatefulSet/b",
			ScaleTarget{ComponentRef: "a", Kind: ScaleTargetStatefulSet, Name: "b"}, ""},
		{"daemonset", "component:a/DaemonSet/b",
			ScaleTarget{ComponentRef: "a", Kind: ScaleTargetDaemonSet, Name: "b"}, ""},
		{"dotted names", "component:gpu.operator/Deployment/nvidia.driver",
			ScaleTarget{ComponentRef: "gpu.operator", Kind: ScaleTargetDeployment, Name: "nvidia.driver"}, ""},
		{"no prefix", "nfd/Deployment/nfd-master", ScaleTarget{}, `must start with "component:"`},
		{"wrong prefix", "node:nfd/Deployment/x", ScaleTarget{}, `must start with "component:"`},
		{"too few segments", "component:nfd/Deployment", ScaleTarget{}, "<componentRef>/<Kind>/<name>"},
		{"too many segments", "component:nfd/Deployment/a/b", ScaleTarget{}, "<componentRef>/<Kind>/<name>"},
		{"empty componentRef", "component:/Deployment/x", ScaleTarget{}, "componentRef"},
		{"empty name", "component:nfd/Deployment/", ScaleTarget{}, "name"},
		{"unknown kind", "component:nfd/Job/x", ScaleTarget{}, `kind "Job" must be one of`},
		{"lowercase kind", "component:nfd/deployment/x", ScaleTarget{}, `kind "deployment" must be one of`},
		{"namespace in the target", "component:nfd/Deployment/kube-system:x", ScaleTarget{}, "name"},
		{"uppercase name", "component:nfd/Deployment/NFD", ScaleTarget{}, "name"},
		{"componentRef with a space", "component:n fd/Deployment/x", ScaleTarget{}, "componentRef"},
		{"empty target", "", ScaleTarget{}, `must start with "component:"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseScaleTarget(tt.target)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseScaleTarget(%q) = %v", tt.target, err)
				}
				if got != tt.want {
					t.Errorf("ParseScaleTarget(%q) = %+v, want %+v", tt.target, got, tt.want)
				}
				return
			}
			// The reported code decides the CLI exit code once the scale
			// preflight surfaces a bad target, so it is asserted alongside
			// the message rather than left to a bare non-nil check.
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			if got != (ScaleTarget{}) {
				t.Errorf("ParseScaleTarget(%q) returned %+v with an error, want the zero target", tt.target, got)
			}
		})
	}
}

func TestScaleVocabularyAccessors(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  []string
		want []string
	}{
		{"prerequisite kinds", ScalePrerequisiteKinds(), []string{"apiGroupServed", "componentReady", "snapshot"}},
		{"observation kinds", ScaleObservationKinds(), []string{"podLifecycle", "readyTransition", "runnerMeasurement"}},
		{"measurement sources", ScaleMeasurementSources(), []string{"observation", "runner"}},
		{"target kinds", ScaleTargetKinds(), []string{"DaemonSet", "Deployment", "StatefulSet"}},
		{"operations", ScaleOperations(), []string{"restart"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("= %v, want %v", tc.got, tc.want)
			}
			if !sortedStrings(tc.got) {
				t.Errorf("= %v, want it sorted", tc.got)
			}
		})
	}
}

func sortedStrings(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] > s[i] {
			return false
		}
	}
	return true
}

// TestVocabularyAccessorsMatchTheClosedSets keeps the hand-written sorted
// lists used in error messages from drifting from the maps that actually
// decide acceptance — a drift that would advertise a value nothing accepts,
// or hide one that is accepted.
func TestVocabularyAccessorsMatchTheClosedSets(t *testing.T) {
	if len(ScaleTargetKinds()) != len(scaleTargetKinds) {
		t.Errorf("ScaleTargetKinds() = %v, but %d kinds are accepted", ScaleTargetKinds(), len(scaleTargetKinds))
	}
	for _, k := range ScaleTargetKinds() {
		if !scaleTargetKinds[ScaleTargetKind(k)] {
			t.Errorf("ScaleTargetKinds() advertises %q, which ParseScaleTarget rejects", k)
		}
	}
	if len(ScaleOperations()) != len(scaleOperations) {
		t.Errorf("ScaleOperations() = %v, but %d operations are accepted", ScaleOperations(), len(scaleOperations))
	}
	for _, op := range ScaleOperations() {
		if !scaleOperations[ScaleOperation(op)] {
			t.Errorf("ScaleOperations() advertises %q, which Validate rejects", op)
		}
	}
}
