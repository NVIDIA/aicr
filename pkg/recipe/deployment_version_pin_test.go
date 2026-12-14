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
	"fmt"
	"sort"
	"strings"
	"testing"

	"aicr.run/pkg/constraints/expr"
)

// TestDeploymentVersionConstraintsAdmitPins fails when a resolved recipe's
// Deployment.<component>.version constraint rejects that recipe's own pin for
// the component.
//
// The pin is the chart version or Kustomize tag, while the deployment check
// measures the running version, so this holds only for components whose chart
// version tracks the version the check measures, as gpu-operator's does.
func TestDeploymentVersionConstraintsAdmitPins(t *testing.T) {
	ctx := context.Background()
	store, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("loadMetadataStore: %v", err)
	}

	names := make([]string, 0, len(store.Overlays))
	declared := make(map[string]Criteria, len(store.Overlays))
	for name, overlay := range store.Overlays {
		names = append(names, name)
		if overlay.Spec.Criteria != nil {
			declared[name] = *overlay.Spec.Criteria
		}
	}
	sort.Strings(names)

	checked := 0
	check := func(label string, result *RecipeResult) {
		n, problems := deploymentVersionPinProblems(result)
		checked += n
		for _, p := range problems {
			t.Errorf("%s: %s", label, p)
		}
	}
	for _, name := range names {
		filled, ok := declared[name]
		if !ok {
			continue
		}
		// FillUnsetWithAny writes through its receiver, and the store is the
		// shared cached catalog.
		criteria := filled.FillUnsetWithAny()
		result, err := store.BuildRecipeResult(ctx, criteria)
		if err != nil {
			t.Errorf("%s: BuildRecipeResult: %v", name, err)
			continue
		}
		check(name, result)

		effective, err := store.resolveProfileDeclaration(store.FindMatchingOverlays(criteria))
		if err != nil {
			t.Errorf("%s: resolveProfileDeclaration: %v", name, err)
			continue
		}
		if effective == nil {
			continue
		}
		values := make([]string, 0, len(effective.Declaration.Values))
		for value := range effective.Declaration.Values {
			values = append(values, value)
		}
		sort.Strings(values)
		for _, value := range values {
			selection := effective.Declaration.Name + "=" + value
			result, err := store.BuildRecipeResultWithProfile(ctx, criteria, selection)
			if err != nil {
				t.Errorf("%s with %s: BuildRecipeResultWithProfile: %v", name, selection, err)
				continue
			}
			check(name+" with "+selection, result)
		}
	}

	for _, name := range names {
		want, ok := declared[name]
		if !ok {
			continue
		}
		got := store.Overlays[name].Spec.Criteria
		switch {
		case got == nil:
			t.Errorf("%s: resolving recipes cleared the cached overlay's criteria %+v", name, want)
		case *got != want:
			t.Errorf("%s: resolving recipes changed the cached overlay's criteria from %+v to %+v", name, want, *got)
		}
	}

	if checked == 0 {
		t.Fatal("no Deployment.<component>.version constraint was compared against a pin. " +
			"The constraint naming or the resolved componentRefs changed, so this test checks nothing. " +
			"Update deploymentVersionComponent or the pin lookup in deploymentVersionPinProblems to match")
	}
	t.Logf("compared %d deployment version constraints against recipe pins", checked)
}

// deploymentVersionPinProblems compares each Deployment.<component>.version
// constraint in result with result's pin for that component. checked counts
// the constraints compared, and problems describes each one that rejects the
// pin, fails to parse, or cannot be evaluated against it. A constraint naming a
// component that result does not enable, or enables without a pin, is not
// compared.
func deploymentVersionPinProblems(result *RecipeResult) (checked int, problems []string) {
	if result.Validation == nil || result.Validation.Deployment == nil {
		return 0, nil
	}
	for _, c := range result.Validation.Deployment.Constraints {
		component, ok := deploymentVersionComponent(c.Name)
		if !ok {
			continue
		}
		ref := result.GetComponentRef(component)
		if ref == nil || !ref.IsEnabled() {
			continue
		}
		pin := ref.Version
		if ref.Type == ComponentTypeKustomize {
			pin = ref.Tag
		}
		if pin == "" {
			continue
		}
		checked++
		parsed, err := expr.ParseConstraintExpression(c.Value)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s %q does not parse: %v", c.Name, c.Value, err))
			continue
		}
		satisfied, err := parsed.Evaluate(pin)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s %q cannot be evaluated against the %s pin %q: %v",
				c.Name, c.Value, component, pin, err))
		case !satisfied:
			problems = append(problems, fmt.Sprintf("%s %q rejects the recipe's own %s pin %q. "+
				"Change the constraint or the pin so the constraint admits it",
				c.Name, c.Value, component, pin))
		}
	}
	return checked, problems
}

// deploymentVersionComponent returns the component in a constraint name of
// the form Deployment.<component>.version, and ok reports whether name has
// that form.
func deploymentVersionComponent(name string) (component string, ok bool) {
	rest, found := strings.CutPrefix(name, "Deployment.")
	if !found {
		return "", false
	}
	component, found = strings.CutSuffix(rest, ".version")
	if !found || component == "" || strings.Contains(component, ".") {
		return "", false
	}
	return component, true
}

func TestDeploymentVersionPinProblems(t *testing.T) {
	helm := func(name, version string) ComponentRef {
		return ComponentRef{Name: name, Type: ComponentTypeHelm, Version: version}
	}
	deployment := func(cs ...Constraint) *ValidationConfig {
		return &ValidationConfig{Deployment: &ValidationPhase{Constraints: cs}}
	}
	operatorFloor := func(value string) Constraint {
		return Constraint{Name: "Deployment.gpu-operator.version", Value: value}
	}

	tests := []struct {
		name        string
		refs        []ComponentRef
		validation  *ValidationConfig
		wantChecked int
		wantProblem bool
	}{
		{"floor below pin", []ComponentRef{helm("gpu-operator", "v26.7.3")}, deployment(operatorFloor(">= v25.10.0")), 1, false},
		{"floor equals pin", []ComponentRef{helm("gpu-operator", "v26.7.3")}, deployment(operatorFloor(">= v26.7.3")), 1, false},
		{"floor above pin", []ComponentRef{helm("gpu-operator", "v26.7.0")}, deployment(operatorFloor(">= v26.7.1")), 1, true},
		{"strict floor at pin", []ComponentRef{helm("gpu-operator", "v26.7.3")}, deployment(operatorFloor("> v26.7.3")), 1, true},
		{"exact pin matches", []ComponentRef{helm("gpu-operator", "v26.7.3")}, deployment(operatorFloor("= v26.7.3")), 1, false},
		{"exact pin differs", []ComponentRef{helm("gpu-operator", "v26.7.0")}, deployment(operatorFloor("= v26.7.3")), 1, true},
		{"v prefix ignored", []ComponentRef{helm("gpu-operator", "26.7.3")}, deployment(operatorFloor(">= v26.7.3")), 1, false},
		{"unparseable constraint", []ComponentRef{helm("gpu-operator", "v26.7.3")}, deployment(operatorFloor(">=")), 1, true},
		{"non-version pin", []ComponentRef{helm("gpu-operator", "main")}, deployment(operatorFloor(">= v25.10.0")), 1, true},
		{
			"kustomize compares tag",
			[]ComponentRef{{Name: "my-app", Type: ComponentTypeKustomize, Tag: "v1.2.0", Version: "9.9.9"}},
			deployment(Constraint{Name: "Deployment.my-app.version", Value: ">= v1.3.0"}),
			1, true,
		},
		{
			"disabled component",
			[]ComponentRef{{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v26.7.0", Overrides: map[string]any{"enabled": false}}},
			deployment(operatorFloor(">= v99.0.0")),
			0, false,
		},
		{"unpinned component", []ComponentRef{helm("gpu-operator", "")}, deployment(operatorFloor(">= v25.10.0")), 0, false},
		{
			"constraint names no component",
			[]ComponentRef{helm("gpu-operator", "v26.7.3")},
			deployment(Constraint{Name: "Deployment.gpu-driver.version", Value: ">= 580.95.05"}),
			0, false,
		},
		{
			"other constraint names ignored",
			[]ComponentRef{helm("gpu-operator", "v26.7.3")},
			deployment(Constraint{Name: "Deployment.gpu-operator.image", Value: ">= v99.0.0"}),
			0, false,
		},
		{"no deployment phase", []ComponentRef{helm("gpu-operator", "v26.7.3")}, &ValidationConfig{}, 0, false},
		{"no validation", []ComponentRef{helm("gpu-operator", "v26.7.3")}, nil, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &RecipeResult{ComponentRefs: tt.refs, Validation: tt.validation}
			checked, problems := deploymentVersionPinProblems(result)
			if checked != tt.wantChecked {
				t.Errorf("checked = %d, want %d", checked, tt.wantChecked)
			}
			if got := len(problems) > 0; got != tt.wantProblem {
				t.Errorf("problems = %q, wantProblem %v", problems, tt.wantProblem)
			}
		})
	}
}
