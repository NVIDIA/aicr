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

package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestResolveComponentNamespace(t *testing.T) {
	const component, defaultNamespace, moved = "gpu-operator", "gpu-operator", "gpu-moved"
	tests := []struct {
		name       string
		input      *v1.ValidationInput
		want       string
		fromRecipe bool
	}{
		{name: "standalone run without a recipe", input: nil, want: defaultNamespace},
		{name: "no componentRefs", input: validationInputWithRefs(), want: defaultNamespace},
		{
			name:       "enabled ref with a namespace",
			input:      validationInputWithRefs(recipe.ComponentRef{Name: component, Namespace: moved}),
			want:       moved,
			fromRecipe: true,
		},
		{
			name:       "surrounding whitespace is trimmed",
			input:      validationInputWithRefs(recipe.ComponentRef{Name: component, Namespace: " " + moved + " "}),
			want:       moved,
			fromRecipe: true,
		},
		{name: "enabled ref without a namespace", input: validationInputWithRefs(enabledRef(component)), want: defaultNamespace},
		{
			name:  "blank namespace",
			input: validationInputWithRefs(recipe.ComponentRef{Name: component, Namespace: "  "}),
			want:  defaultNamespace,
		},
		{
			name: "disabled ref",
			input: validationInputWithRefs(recipe.ComponentRef{
				Name: component, Namespace: moved, Overrides: map[string]any{"enabled": false}}),
			want: defaultNamespace,
		},
		{
			name:  "another component's namespace",
			input: validationInputWithRefs(recipe.ComponentRef{Name: draDriverComponentName, Namespace: moved}),
			want:  defaultNamespace,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &validators.Context{Ctx: context.Background(), ValidationInput: tt.input}
			got, source := resolveComponentNamespace(ctx, component, defaultNamespace)
			if got != tt.want {
				t.Errorf("namespace = %q, want %q", got, tt.want)
			}
			if fromRecipe := strings.HasPrefix(source, "resolved recipe componentRef"); fromRecipe != tt.fromRecipe {
				t.Errorf("source = %q, want from the recipe: %t", source, tt.fromRecipe)
			}
		})
	}
}

// probedNamespaces returns the namespaces of every request the clientset saw on
// resource, in order.
func probedNamespaces(clientset *k8sfake.Clientset, resource string) []string {
	var namespaces []string
	for _, action := range clientset.Actions() {
		if action.GetResource().Resource == resource {
			namespaces = append(namespaces, action.GetNamespace())
		}
	}
	return namespaces
}

// TestChecksProbeTheRecipeNamespace: a recipe that installs a component into
// another namespace makes each check look for it there, and a run without a
// recipe keeps looking in the default namespace (#4239). The clientset holds no
// objects, so every check stops at its first lookup; what matters is where it
// looked.
func TestChecksProbeTheRecipeNamespace(t *testing.T) {
	const moved = "moved-by-recipe"
	tests := []struct {
		name             string
		component        string
		defaultNamespace string
		run              func(ctx *validators.Context)
		resources        []string
	}{
		{
			name:             "gpu-operator-health",
			component:        gpuOperatorComponent,
			defaultNamespace: defaults.GPUOperatorNamespace,
			run:              func(ctx *validators.Context) { _ = CheckGPUOperatorHealth(ctx) },
			resources:        []string{"deployments"},
		},
		{
			name:             "secure-accelerator-access baseline",
			component:        gpuOperatorComponent,
			defaultNamespace: defaults.GPUOperatorNamespace,
			run: func(ctx *validators.Context) {
				collectSecureAccessBaselineArtifacts(ctx, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), "")
			},
			resources: []string{"pods", "daemonsets"},
		},
		{
			name:             "robust-controller on Kubeflow Trainer",
			component:        kubeflowTrainerComponent,
			defaultNamespace: kubeflowTrainerNamespace,
			run:              func(ctx *validators.Context) { _ = checkRobustKubeflowTrainer(ctx) },
			resources:        []string{"deployments"},
		},
		{
			name:             "robust-controller on Dynamo",
			component:        dynamoPlatformComponent,
			defaultNamespace: namespaceDynamoSystem,
			run:              func(ctx *validators.Context) { _ = checkRobustDynamo(ctx) },
			resources:        []string{"deployments"},
		},
	}
	for _, tt := range tests {
		for _, recipeMoves := range []bool{true, false} {
			want := tt.defaultNamespace
			var input *v1.ValidationInput
			if recipeMoves {
				want = moved
				input = validationInputWithRefs(recipe.ComponentRef{Name: tt.component, Namespace: moved})
			}
			t.Run(tt.name+" in "+want, func(t *testing.T) {
				clientset := k8sfake.NewClientset()
				tt.run(&validators.Context{Ctx: context.Background(), Clientset: clientset, ValidationInput: input})
				for _, resource := range tt.resources {
					got := probedNamespaces(clientset, resource)
					if len(got) == 0 || slices.ContainsFunc(got, func(ns string) bool { return ns != want }) {
						t.Errorf("%s requested in namespaces %v, want only %q", resource, got, want)
					}
				}
			})
		}
	}
}

func TestAcceleratorMetricsURLFollowsTheRecipe(t *testing.T) {
	tests := []struct {
		name  string
		input *v1.ValidationInput
		want  string
	}{
		{
			name:  "standalone run",
			input: nil,
			want:  "http://nvidia-dcgm-exporter.gpu-operator.svc:9400/metrics",
		},
		{
			name:  "recipe installs gpu-operator elsewhere",
			input: validationInputWithRefs(recipe.ComponentRef{Name: gpuOperatorComponent, Namespace: "gpu-moved"}),
			want:  "http://nvidia-dcgm-exporter.gpu-moved.svc:9400/metrics",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &validators.Context{Ctx: context.Background(), ValidationInput: tt.input}
			if got := acceleratorMetricsURL(ctx); got != tt.want {
				t.Errorf("acceleratorMetricsURL() = %q, want %q", got, tt.want)
			}
		})
	}
}
