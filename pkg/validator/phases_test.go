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
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func TestParsePhaseSelection(t *testing.T) {
	tests := []struct {
		name       string
		phaseStrs  []string
		wantPhases []Phase
		wantErr    bool
		errContain string
	}{
		{
			name:       "empty defaults to all (nil)",
			phaseStrs:  []string{},
			wantPhases: nil,
		},
		{
			name:       "all returns nil",
			phaseStrs:  []string{"all"},
			wantPhases: nil,
		},
		{
			name:       "single deployment phase",
			phaseStrs:  []string{"deployment"},
			wantPhases: []Phase{PhaseDeployment},
		},
		{
			name:       "single performance phase",
			phaseStrs:  []string{"performance"},
			wantPhases: []Phase{PhasePerformance},
		},
		{
			name:       "single conformance phase",
			phaseStrs:  []string{"conformance"},
			wantPhases: []Phase{PhaseConformance},
		},
		{
			name:       "multiple phases",
			phaseStrs:  []string{"deployment", "conformance"},
			wantPhases: []Phase{PhaseDeployment, PhaseConformance},
		},
		{
			name:       "duplicate phases deduplicated",
			phaseStrs:  []string{"deployment", "deployment", "conformance"},
			wantPhases: []Phase{PhaseDeployment, PhaseConformance},
		},
		{
			name:       "all repeated returns nil",
			phaseStrs:  []string{"all", "all"},
			wantPhases: nil,
		},
		{
			name:       "all combined with specific phase is rejected",
			phaseStrs:  []string{"deployment", "all", "conformance"},
			wantErr:    true,
			errContain: "cannot be combined",
		},
		{
			name:       "invalid phase",
			phaseStrs:  []string{"invalid"},
			wantErr:    true,
			errContain: "invalid phase",
		},
		{
			name:       "invalid phase is caught even when all is also present",
			phaseStrs:  []string{"all", "garbage"},
			wantErr:    true,
			errContain: "invalid phase",
		},
		{
			name:       "scale alone is accepted",
			phaseStrs:  []string{"scale"},
			wantPhases: []Phase{PhaseScale},
		},
		{
			name:       "scale repeated collapses",
			phaseStrs:  []string{"scale", "scale"},
			wantPhases: []Phase{PhaseScale},
		},
		{
			name:       "scale then deployment is rejected",
			phaseStrs:  []string{"scale", "deployment"},
			wantErr:    true,
			errContain: "cannot be combined",
		},
		{
			name:       "deployment then scale is rejected",
			phaseStrs:  []string{"deployment", "scale"},
			wantErr:    true,
			errContain: "cannot be combined",
		},
		{
			name:       "scale with all is rejected",
			phaseStrs:  []string{"scale", "all"},
			wantErr:    true,
			errContain: "cannot be combined",
		},
		{
			name:       "readiness is invalid (not supported in v2)",
			phaseStrs:  []string{"readiness"},
			wantErr:    true,
			errContain: "invalid phase",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePhaseSelection(tt.phaseStrs)

			if (err != nil) != tt.wantErr {
				t.Errorf("ParsePhaseSelection() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr && tt.errContain != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errContain) {
					t.Errorf("ParsePhaseSelection() error = %v, want error containing %q",
						err, tt.errContain)
				}
				return
			}

			if len(got) != len(tt.wantPhases) {
				t.Errorf("ParsePhaseSelection() got %d phases, want %d",
					len(got), len(tt.wantPhases))
				return
			}

			for i, phase := range got {
				if phase != tt.wantPhases[i] {
					t.Errorf("ParsePhaseSelection() phase[%d] = %v, want %v",
						i, phase, tt.wantPhases[i])
				}
			}
		})
	}
}

func TestScaleIsExplicitOnly(t *testing.T) {
	if slices.Contains(PhaseOrder, PhaseScale) {
		t.Errorf("PhaseOrder %v must not contain %q: the default run never includes scale", PhaseOrder, PhaseScale)
	}
	if !slices.Contains(PhaseNames, string(PhaseScale)) || !slices.Contains(PhaseNames, PhaseAll) {
		t.Errorf("PhaseNames %v must list %q and %q", PhaseNames, PhaseScale, PhaseAll)
	}
	if p, ok := ParsePhase("scale"); !ok || p != PhaseScale {
		t.Errorf("ParsePhase(scale) = %v, %v", p, ok)
	}
	if got, err := ParsePhaseSelection([]string{"all"}); err != nil || got != nil {
		t.Errorf("ParsePhaseSelection(all) = %v, %v; want nil selection", got, err)
	}
	_, err := ParsePhaseSelection([]string{"bogus"})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "scale")
}

func TestUniquePhases(t *testing.T) {
	a, b, c := PhaseDeployment, PhaseConformance, PhasePerformance
	tests := []struct {
		name string
		in   []Phase
		want []Phase
	}{
		{name: "nil stays nil"},
		{name: "empty", in: []Phase{}, want: []Phase{}},
		{name: "first occurrence in order", in: []Phase{a, b, a, c, b}, want: []Phase{a, b, c}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(tt.in)
			got := UniquePhases(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("UniquePhases(%v) = %#v, want %#v", tt.in, got, tt.want)
			}
			if !slices.Equal(tt.in, before) {
				t.Errorf("input modified: %v, was %v", tt.in, before)
			}
		})
	}
}

func TestDeclaredPhases(t *testing.T) {
	phase := &recipe.ValidationPhase{}
	tests := []struct {
		name string
		in   *recipe.ValidationConfig
		want []string
	}{
		{"nil config", nil, nil},
		{"empty config", &recipe.ValidationConfig{}, nil},
		{"deployment and conformance", &recipe.ValidationConfig{Conformance: phase, Deployment: phase},
			[]string{"deployment", "conformance"}},
		{"every phase", &recipe.ValidationConfig{Performance: phase, Conformance: phase, Deployment: phase},
			[]string{"deployment", "conformance", "performance"}},
		{"readiness and scale ignored",
			&recipe.ValidationConfig{Readiness: phase, Scale: &recipe.ScalePhase{Checks: []string{"s"}}, Performance: phase},
			[]string{"performance"}},
		{"only readiness and scale", &recipe.ValidationConfig{Readiness: phase, Scale: &recipe.ScalePhase{}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DeclaredPhases(tt.in); !slices.Equal(got, tt.want) {
				t.Errorf("DeclaredPhases() = %q, want %q", got, tt.want)
			}
		})
	}
}

// An empty config catches a phase added to PhaseOrder that DeclaredPhases does
// not handle, because an unhandled phase counts as declared.
func TestDeclaredPhasesCoversPhaseOrder(t *testing.T) {
	var all recipe.ValidationConfig
	fields := reflect.ValueOf(&all).Elem()
	for i := range fields.NumField() {
		if f := fields.Field(i); f.Kind() == reflect.Pointer {
			f.Set(reflect.New(f.Type().Elem()))
		}
	}
	want := make([]string, len(PhaseOrder))
	for i, p := range PhaseOrder {
		want[i] = string(p)
	}
	if got := DeclaredPhases(&all); !slices.Equal(got, want) {
		t.Errorf("DeclaredPhases(every phase) = %q, want %q", got, want)
	}
	if got := DeclaredPhases(&recipe.ValidationConfig{}); len(got) != 0 {
		t.Errorf("DeclaredPhases(no phases) = %q, want none: handle each phase of PhaseOrder", got)
	}
}
