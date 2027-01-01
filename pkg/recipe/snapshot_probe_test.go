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

package recipe

import (
	"context"
	stderrors "errors"
	"reflect"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func gatedOverlay(name string, criteria *Criteria, constraints ...Constraint) *RecipeMetadata {
	o := covOverlay(name, criteria, "")
	o.Spec.Constraints = constraints
	return o
}

// TestSnapshotProbeCoverageError covers shapes the stock catalog does not
// have. A constraint passes when its value is "ok", and CRITERIA in a wanted
// message stands for the query.
func TestSnapshotProbeCoverageError(t *testing.T) {
	ok := Constraint{Name: "K8s.server.version", Value: "ok"}
	fail := Constraint{Name: "K8s.server.version", Value: "fail"}
	broken := Constraint{Name: "K8s.server.version", Value: "broken"}
	evaluator := func(c Constraint) ConstraintEvalResult {
		if c.Value == "broken" {
			return ConstraintEvalResult{Error: aicrerrors.New(aicrerrors.ErrCodeInternal, "cannot evaluate")}
		}
		return ConstraintEvalResult{Passed: c.Value == "ok", Actual: "observed"}
	}
	many := make([]Constraint, 0, maxExclusionReasons+2)
	for _, suffix := range []string{"g", "f", "e", "d", "c", "b", "a"} {
		many = append(many, Constraint{Name: "K8s.server." + suffix, Value: "fail"})
	}

	eks := &Criteria{Service: CriteriaServiceEKS}
	eksOn := func(platform CriteriaPlatformType, os CriteriaOSType) *Criteria {
		return &Criteria{Service: CriteriaServiceEKS, Platform: platform, OS: os}
	}
	const eksExcluded = "recipes providing service 'eks' for CRITERIA are excluded by constraints the snapshot does not meet"
	const reason = "K8s.server.version (requires fail, snapshot has observed)"

	tests := []struct {
		name            string
		overlays        []*RecipeMetadata
		criteria        *Criteria
		wantMessage     string
		wantCompletions []map[string]string
		wantExcluded    bool
	}{
		{
			name: "only the platform that resolves is suggested",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks", eks, fail),
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), ok),
				gatedOverlay("eks-slurm", eksOn("slurm", ""), fail),
			},
			criteria: eks,
			// eks itself still fails when a platform is added, so the
			// kubeflow overlay has to carry the service alone.
			wantMessage: eksExcluded + ": " + reason +
				"; service 'eks' for CRITERIA requires platform (valid: kubeflow)",
			wantCompletions: []map[string]string{{"platform": "kubeflow"}},
			wantExcluded:    true,
		},
		{
			name: "a larger completion survives its failing subset",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks", eks, fail),
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), fail),
				gatedOverlay("eks-ubuntu-kubeflow", eksOn("kubeflow", "ubuntu"), ok),
			},
			criteria: eks,
			wantMessage: eksExcluded + ": " + reason +
				"; service 'eks' requires additional criteria; supported combinations: (os=ubuntu, platform=kubeflow)",
			wantCompletions: []map[string]string{{"os": "ubuntu", "platform": "kubeflow"}},
			wantExcluded:    true,
		},
		{
			name: "a completion that cannot be evaluated is not suggested",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks", eks, fail),
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), broken),
			},
			criteria: eks,
			wantMessage: eksExcluded + ": " + reason +
				"; others cannot be checked against the snapshot: [INTERNAL] cannot evaluate",
			wantCompletions: []map[string]string{},
			wantExcluded:    true,
		},
		{
			name: "an unrelated excluded overlay is not blamed",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks", eks, fail),
				gatedOverlay("monitoring", &Criteria{}, Constraint{Name: "K8s.server.other", Value: "fail"}),
			},
			criteria:        eks,
			wantMessage:     eksExcluded + ": " + reason,
			wantCompletions: []map[string]string{},
			wantExcluded:    true,
		},
		{
			name:     "reasons are deduplicated, sorted and bounded",
			overlays: []*RecipeMetadata{gatedOverlay("eks-1", eks, many...), gatedOverlay("eks-2", eks, many...)},
			criteria: eks,
			wantMessage: eksExcluded + ": K8s.server.a (requires fail, snapshot has observed), " +
				"K8s.server.b (requires fail, snapshot has observed), K8s.server.c (requires fail, snapshot has observed), " +
				"K8s.server.d (requires fail, snapshot has observed), K8s.server.e (requires fail, snapshot has observed), " +
				"and 2 more",
			wantCompletions: []map[string]string{},
			wantExcluded:    true,
		},
		{
			name: "a passing snapshot leaves the catalog's suggestions",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), ok),
				gatedOverlay("eks-slurm", eksOn("slurm", ""), ok),
			},
			criteria:        eks,
			wantMessage:     "service 'eks' for CRITERIA requires platform (valid: kubeflow, slurm)",
			wantCompletions: []map[string]string{{"platform": "kubeflow"}, {"platform": "slurm"}},
		},
		{
			// The os and platform completions come from different overlays.
			// Neither resolves alone; stating both does.
			name: "completions that only resolve together are kept",
			overlays: []*RecipeMetadata{
				gatedOverlay("inference-ubuntu", &Criteria{OS: "ubuntu", Intent: "inference"}, ok),
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), ok),
			},
			criteria: &Criteria{Service: CriteriaServiceEKS, OS: CriteriaOSUbuntu},
			wantMessage: "service 'eks' for CRITERIA requires platform (valid: kubeflow); " +
				"os 'ubuntu' for CRITERIA requires intent (valid: inference)",
			wantCompletions: []map[string]string{{"platform": "kubeflow"}},
		},
		{
			// The SDK may still relax a stated dimension here, because no
			// overlay the query matched was excluded.
			name: "failing completions do not mark the dimension excluded",
			overlays: []*RecipeMetadata{
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), fail),
				gatedOverlay("monitoring", &Criteria{}, Constraint{Name: "K8s.server.other", Value: "fail"}),
			},
			criteria:        eks,
			wantMessage:     eksExcluded + ": " + reason,
			wantCompletions: []map[string]string{},
		},
		{
			name: "a completion that would drop a recipe is not suggested",
			overlays: []*RecipeMetadata{
				gatedOverlay("h100", &Criteria{Accelerator: "h100"}, ok),
				gatedOverlay("eks-training", &Criteria{Service: "eks", Intent: "training"}, ok),
				gatedOverlay("h100-eks-training", &Criteria{Service: "eks", Accelerator: "h100", Intent: "training"}, fail),
				gatedOverlay("h100-eks-ubuntu-training",
					&Criteria{Service: "eks", Accelerator: "h100", Intent: "training", OS: "ubuntu"}, ok),
			},
			criteria: &Criteria{Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100},
			wantMessage: "service 'eks' requires additional criteria; " +
				"supported combinations: (intent=training, os=ubuntu)",
			wantCompletions: []map[string]string{{"intent": "training", "os": "ubuntu"}},
		},
		{
			name: "every recipe that rules a completion out is named",
			overlays: []*RecipeMetadata{
				gatedOverlay("h100", &Criteria{Accelerator: "h100"}, ok),
				gatedOverlay("eks-training", &Criteria{Service: "eks", Intent: "training"}, ok),
				gatedOverlay("h100-eks-training", &Criteria{Service: "eks", Accelerator: "h100", Intent: "training"}, fail),
				gatedOverlay("h100-eks-ubuntu-training",
					&Criteria{Service: "eks", Accelerator: "h100", Intent: "training", OS: "ubuntu"},
					Constraint{Name: "K8s.server.other", Value: "fail"}),
			},
			criteria: &Criteria{Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100},
			wantMessage: eksExcluded + ": K8s.server.other (requires fail, snapshot has observed), " +
				reason,
			wantCompletions: []map[string]string{},
		},
		{
			name: "a completion that then demands an os the snapshot fails is not suggested",
			overlays: []*RecipeMetadata{
				gatedOverlay("h100", &Criteria{Accelerator: "h100"}, ok),
				gatedOverlay("eks-training", &Criteria{Service: "eks", Intent: "training"}, ok),
				gatedOverlay("h100-eks-ubuntu-training",
					&Criteria{Service: "eks", Accelerator: "h100", Intent: "training", OS: "ubuntu"}, fail),
			},
			criteria:        &Criteria{Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100},
			wantMessage:     eksExcluded + ": " + reason,
			wantCompletions: []map[string]string{},
		},
		{
			name: "no suggestion while another dimension is ruled out",
			overlays: []*RecipeMetadata{
				gatedOverlay("inference-ubuntu", &Criteria{OS: "ubuntu", Intent: "inference"}, fail),
				gatedOverlay("eks-kubeflow", eksOn("kubeflow", ""), ok),
			},
			criteria: &Criteria{Service: CriteriaServiceEKS, OS: CriteriaOSUbuntu},
			wantMessage: "recipes providing os 'ubuntu' for CRITERIA " +
				"are excluded by constraints the snapshot does not meet: " + reason,
			wantCompletions: []map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := covStore(t, tt.overlays...).BuildRecipeResultWithEvaluator(context.Background(), tt.criteria, evaluator)
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
			var se *aicrerrors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("error = %v, want a StructuredError", err)
			}
			want := strings.ReplaceAll(tt.wantMessage, "CRITERIA", tt.criteria.String())
			if se.Message != want {
				t.Errorf("message:\n got %s\nwant %s", se.Message, want)
			}
			entries, _ := se.Context["uncovered"].([]map[string]any)
			if len(entries) == 0 {
				t.Fatalf("details.uncovered = %v, want entries", se.Context["uncovered"])
			}
			if got := entries[0]["constraintExcluded"]; got != tt.wantExcluded {
				t.Errorf("constraintExcluded = %v, want %v", got, tt.wantExcluded)
			}
			if got := entries[0]["validCompletions"]; !reflect.DeepEqual(got, tt.wantCompletions) {
				t.Errorf("validCompletions = %v, want %v", got, tt.wantCompletions)
			}
		})
	}
}

// TestSnapshotProbeStrictGap covers a demand for an os when the only overlay
// that would satisfy it fails the snapshot.
func TestSnapshotProbeStrictGap(t *testing.T) {
	criteria := &Criteria{Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100}
	leaf := func(os CriteriaOSType, value string) *RecipeMetadata {
		return gatedOverlay("h100-eks-"+string(os),
			&Criteria{Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100, OS: os},
			Constraint{Name: "OS.release.VERSION_ID", Value: value})
	}
	evaluator := func(c Constraint) ConstraintEvalResult {
		if c.Value == "missing" {
			return ConstraintEvalResult{Error: aicrerrors.New(aicrerrors.ErrCodeNotFound, "not in snapshot")}
		}
		return ConstraintEvalResult{Passed: true}
	}
	tests := []struct {
		name       string
		rhel       string
		want       string
		wantValues []string
	}{
		{"one os resolves", "ok", "specify os (valid: rhel)", []string{"rhel"}},
		{"no os resolves", "missing", "recipes providing os 'rhel', 'ubuntu' for CRITERIA " +
			"are excluded by constraints the snapshot does not meet: " +
			"OS.release.VERSION_ID (requires missing, snapshot has no value)", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := covStore(t,
				covOverlay("eks", &Criteria{Service: CriteriaServiceEKS}, ""),
				covOverlay("h100-any", &Criteria{Accelerator: CriteriaAcceleratorH100}, ""),
				leaf(CriteriaOSUbuntu, "missing"), leaf(CriteriaOSRHEL, tt.rhel))
			_, err := store.BuildRecipeResultWithEvaluator(context.Background(), criteria, evaluator)
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest,
				strings.ReplaceAll(tt.want, "CRITERIA", criteria.String()))
			var se *aicrerrors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("error = %v, want a StructuredError", err)
			}
			entries, _ := se.Context["strictDimensions"].([]map[string]any)
			if len(entries) != 1 || !reflect.DeepEqual(entries[0]["validValues"], tt.wantValues) {
				t.Errorf("strictDimensions = %v, want validValues %v", entries, tt.wantValues)
			}
			if strings.Contains(err.Error(), "specify") != (len(tt.wantValues) > 0) {
				t.Errorf("message %q asks for an os that cannot resolve, or omits one that can", err)
			}
		})
	}
}

// TestSnapshotProbeProfile checks that a completion is suggested only when the
// profile it brings in survives, with the value the caller selected.
func TestSnapshotProbeProfile(t *testing.T) {
	declared := func(name string, criteria *Criteria, constraints ...Constraint) *RecipeMetadata {
		o := gatedOverlay(name, criteria, constraints...)
		o.APIVersion = RecipeProfileAPIVersion
		o.Spec.Profile = &ProfileDeclaration{Name: "gpuStack", Default: "a", Values: map[string]ProfileValue{
			"a": {Constraints: []Constraint{{Name: "K8s.server.version", Value: "a"}}},
			"b": {Constraints: []Constraint{{Name: "K8s.server.version", Value: "b"}}},
		}}
		return o
	}
	inherits := func(o *RecipeMetadata, base string) *RecipeMetadata {
		o.Spec.Base = base
		return o
	}
	kubeflow := &Criteria{Service: CriteriaServiceEKS, Platform: CriteriaPlatformKubeflow}
	criteria := &Criteria{Service: CriteriaServiceEKS, Accelerator: "h100", OS: "ubuntu", Intent: "training"}
	evaluator := func(c Constraint) ConstraintEvalResult {
		return ConstraintEvalResult{Passed: c.Value == "b" || c.Value == "ok", Actual: "observed"}
	}
	tests := []struct {
		name      string
		selection string
		overlays  []*RecipeMetadata
		want      string
	}{
		{"default value fails", "", []*RecipeMetadata{declared("eks-kubeflow", kubeflow)},
			"K8s.server.version (requires a, snapshot has observed)"},
		{"default value fails beside a more specific overlay", "", []*RecipeMetadata{
			declared("eks-kubeflow", kubeflow),
			gatedOverlay("h100-ubuntu-training", &Criteria{Accelerator: "h100", OS: "ubuntu", Intent: "training"})},
			"K8s.server.version (requires a, snapshot has observed)"},
		{"selected value passes", "gpuStack=b", []*RecipeMetadata{declared("eks-kubeflow", kubeflow)},
			"requires platform (valid: kubeflow)"},
		{"declaring overlay fails", "gpuStack=b", []*RecipeMetadata{
			gatedOverlay("eks-kubeflow", kubeflow),
			declared("kubeflow", &Criteria{Platform: CriteriaPlatformKubeflow},
				Constraint{Name: "K8s.server.version", Value: "fail"}),
			gatedOverlay("monitoring", &Criteria{}, Constraint{Name: "K8s.server.other", Value: "fail"})},
			"are excluded by constraints the snapshot does not meet: " +
				"K8s.server.version (requires fail, snapshot has observed)"},
		// Excluding the declaring overlay also drops the h100-any it inherits.
		{"declaring overlay fails and costs coverage", "gpuStack=b", []*RecipeMetadata{
			gatedOverlay("eks-kubeflow", kubeflow),
			gatedOverlay("h100-any", &Criteria{Accelerator: "h100"}),
			inherits(declared("kubeflow", &Criteria{Platform: CriteriaPlatformKubeflow},
				Constraint{Name: "K8s.server.version", Value: "fail"}), "h100-any")},
			"recipes providing service 'eks' for CRITERIA " +
				"are excluded by constraints the snapshot does not meet: " +
				"K8s.server.version (requires fail, snapshot has observed)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := covStore(t, tt.overlays...).BuildRecipeResultWithEvaluatorAndProfile(
				context.Background(), criteria, evaluator, tt.selection)
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest,
				strings.ReplaceAll(tt.want, "CRITERIA", criteria.String()))
		})
	}
}
