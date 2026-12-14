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
	"fmt"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// readyClusterPolicy is the GPU operator's ClusterPolicy reporting state ready.
func readyClusterPolicy() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiGroupNVIDIA + "/v1",
		"kind":       "ClusterPolicy",
		"metadata":   map[string]any{"name": clusterPolicyName},
		"status":     map[string]any{"state": clusterPolicyStateReady},
	}}
}

// TestChecksProbeTheRecipeNamespacePastTheirFirstLookup seeds the object each
// check looks up first, in the recipe's namespace, so the check goes on to its
// later lookups, and holds those to that namespace too.
func TestChecksProbeTheRecipeNamespacePastTheirFirstLookup(t *testing.T) {
	const moved = "moved-by-recipe"
	labeled := availableDeployment(moved, "gpu-operator-controller")
	labeled.Labels = map[string]string{"app.kubernetes.io/name": "gpu-operator"}
	tests := []struct {
		name      string
		component string
		objects   []runtime.Object
		dynamic   func() *dynamicfake.FakeDynamicClient
		run       func(ctx *validators.Context)
		resources []string
	}{
		{
			// The operator Deployment and a ready ClusterPolicy take the check on
			// to the DCGM exporter DaemonSet.
			name:      "gpu-operator-health",
			component: gpuOperatorComponent,
			objects:   []runtime.Object{labeled},
			dynamic: func() *dynamicfake.FakeDynamicClient {
				return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
					map[schema.GroupVersionResource]string{clusterPolicyGVR: "ClusterPolicyList"}, readyClusterPolicy())
			},
			run:       func(ctx *validators.Context) { _ = CheckGPUOperatorHealth(ctx) },
			resources: []string{"deployments", "daemonsets"},
		},
		{
			// The controller Deployment takes the check on to the operator pods.
			name:      "robust-controller on Kubeflow Trainer",
			component: kubeflowTrainerComponent,
			objects:   []runtime.Object{availableDeployment(moved, "kubeflow-trainer-controller-manager")},
			run:       func(ctx *validators.Context) { _ = checkRobustKubeflowTrainer(ctx) },
			resources: []string{"deployments", "pods"},
		},
		{
			name:      "robust-controller on Dynamo",
			component: dynamoPlatformComponent,
			objects:   []runtime.Object{availableDeployment(moved, "dynamo-platform-dynamo-operator-controller-manager")},
			run:       func(ctx *validators.Context) { _ = checkRobustDynamo(ctx) },
			resources: []string{"deployments", "pods"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := k8sfake.NewClientset(tt.objects...)
			ctx := &validators.Context{
				Ctx: context.Background(), Clientset: clientset,
				ValidationInput: validationInputWithRefs(recipe.ComponentRef{Name: tt.component, Namespace: moved}),
			}
			if tt.dynamic != nil {
				ctx.DynamicClient = tt.dynamic()
			}
			tt.run(ctx)
			for _, resource := range tt.resources {
				got := probedNamespaces(clientset, resource)
				if len(got) == 0 || slices.ContainsFunc(got, func(ns string) bool { return ns != moved }) {
					t.Errorf("%s requested in namespaces %v, want only %q", resource, got, moved)
				}
			}
		})
	}
}

// TestDynamoWebhookDryRunUsesTheOperatorNamespace: the invalid
// DynamoGraphDeployment the webhook check submits goes to the namespace the
// Dynamo operator runs in.
func TestDynamoWebhookDryRunUsesTheOperatorNamespace(t *testing.T) {
	const moved = "moved-by-recipe"
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dgdGVR: "DynamoGraphDeploymentList"})
	ctx := &validators.Context{Ctx: context.Background(), DynamicClient: dyn}

	// The fake admits the object, so the check reports a webhook that did not reject.
	if _, err := validateDynamoWebhookRejects(ctx, moved); err == nil {
		t.Fatal("want an error for a webhook that admitted the invalid object")
	}
	var creates []string
	for _, action := range dyn.Actions() {
		if action.GetVerb() == "create" && action.GetResource() == dgdGVR {
			creates = append(creates, action.GetNamespace())
		}
	}
	if !slices.Equal(creates, []string{moved}) {
		t.Fatalf("DynamoGraphDeployment created in namespaces %v, want [%s]", creates, moved)
	}
}

// TestGPUOperatorHealthNeedsAnAvailableLabeledDeployment: a Deployment that
// carries the operator's label but has no available replica fails the check,
// as the exact-name fallback does.
func TestGPUOperatorHealthNeedsAnAvailableLabeledDeployment(t *testing.T) {
	unavailable := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "gpu-operator-controller", Namespace: defaults.GPUOperatorNamespace,
		Labels: map[string]string{"app.kubernetes.io/name": "gpu-operator"},
	}}
	ctx := &validators.Context{
		Ctx: context.Background(), Clientset: k8sfake.NewClientset(unavailable),
		DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{clusterPolicyGVR: "ClusterPolicyList"}, readyClusterPolicy()),
	}
	err := CheckGPUOperatorHealth(ctx)
	if err == nil || !strings.Contains(err.Error(), "has an available replica") {
		t.Fatalf("CheckGPUOperatorHealth() = %v, want the unavailable labeled Deployment reported", err)
	}
}

// TestCheckAcceleratorMetricsScrapesTheRecipeNamespace: the check scrapes the
// DCGM exporter in the namespace the recipe installs gpu-operator into. A
// canceled context fails the fetch at once, naming the URL it was given.
func TestCheckAcceleratorMetricsScrapesTheRecipeNamespace(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := &validators.Context{
		Ctx:             canceled,
		ValidationInput: validationInputWithRefs(recipe.ComponentRef{Name: gpuOperatorComponent, Namespace: "gpu-moved"}),
	}
	err := CheckAcceleratorMetrics(ctx)
	if err == nil || !strings.Contains(err.Error(), "nvidia-dcgm-exporter.gpu-moved.svc") {
		t.Fatalf("CheckAcceleratorMetrics() = %v, want a failed scrape of the exporter in gpu-moved", err)
	}
}

// TestChecksRecordTheNamespaceTheyProbe: the evidence names the namespace a
// check probed and where it came from, for a recipe that moves the component
// and for a run without one.
func TestChecksRecordTheNamespaceTheyProbe(t *testing.T) {
	tests := []struct {
		name       string
		run        func(ctx *validators.Context)
		input      *v1.ValidationInput
		wantLabel  string
		wantNS     string
		wantSource string
	}{
		{
			name:       "gpu-operator-health, moved",
			run:        func(ctx *validators.Context) { _ = CheckGPUOperatorHealth(ctx) },
			input:      validationInputWithRefs(recipe.ComponentRef{Name: gpuOperatorComponent, Namespace: "gpu-moved"}),
			wantLabel:  "GPU operator namespace",
			wantNS:     "gpu-moved",
			wantSource: "resolved recipe componentRef gpu-operator",
		},
		{
			name:       "gpu-operator-health, standalone",
			run:        func(ctx *validators.Context) { _ = CheckGPUOperatorHealth(ctx) },
			wantLabel:  "GPU operator namespace",
			wantNS:     defaults.GPUOperatorNamespace,
			wantSource: "default (no resolved namespace on an enabled gpu-operator componentRef)",
		},
		{
			name:       "gang-scheduling, KAI moved",
			run:        func(ctx *validators.Context) { _ = CheckGangScheduling(ctx) },
			input:      validationInputWithRefs(recipe.ComponentRef{Name: kaiSchedulerName, Namespace: "kai-moved"}),
			wantLabel:  "KAI scheduler namespace",
			wantNS:     "kai-moved",
			wantSource: "resolved recipe componentRef kai-scheduler",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &validators.Context{Ctx: context.Background(), Clientset: k8sfake.NewClientset(), ValidationInput: tt.input}
			out := captureStdout(t, func() { tt.run(ctx) })
			want := fmt.Sprintf("--- %s ---\nNamespace: %s\nSource:    %s\n", tt.wantLabel, tt.wantNS, tt.wantSource)
			if !strings.Contains(out, want) {
				t.Errorf("output does not record\n%s\ngot:\n%s", want, out)
			}
		})
	}
}

// TestCheckRobustDynamoSubmitsTheDryRunInTheOperatorNamespace drives the Dynamo
// path of robust-controller through to its webhook step with a recipe that
// moves dynamo-platform: the invalid DynamoGraphDeployment goes to the moved
// namespace, where the operator runs.
func TestCheckRobustDynamoSubmitsTheDryRunInTheOperatorNamespace(t *testing.T) {
	const moved = "moved-by-recipe"
	webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "dynamo-validating-webhook"},
	}
	clientset := k8sfake.NewClientset(
		availableDeployment(moved, "dynamo-platform-dynamo-operator-controller-manager"), webhook)
	crdGVR := schema.GroupVersionResource{Group: apiGroupAPIExtensions, Version: "v1", Resource: resourceCRDs}
	dgdCRD := &unstructured.Unstructured{Object: map[string]any{
		keyAPIVersion: apiGroupAPIExtensions + "/v1",
		keyKind:       "CustomResourceDefinition",
		keyMetadata:   map[string]any{keyName: "dynamographdeployments.nvidia.com"},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Established", "status": "True", "reason": "InitialNamesAccepted"},
		}},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			crdGVR: "CustomResourceDefinitionList",
			dgdGVR: "DynamoGraphDeploymentList",
			dcdGVR: "DynamoComponentDeploymentList",
		}, dgdCRD)
	ctx := &validators.Context{
		Ctx: context.Background(), Clientset: clientset, DynamicClient: dyn,
		ValidationInput: validationInputWithRefs(recipe.ComponentRef{Name: dynamoPlatformComponent, Namespace: moved}),
	}

	// The fake admits the invalid object, so the check fails at that step.
	if err := checkRobustDynamo(ctx); err == nil || !strings.Contains(err.Error(), "did not reject") {
		t.Fatalf("checkRobustDynamo() = %v, want it to reach the webhook step and report no rejection", err)
	}
	var creates []string
	for _, action := range dyn.Actions() {
		if action.GetVerb() == "create" && action.GetResource() == dgdGVR {
			creates = append(creates, action.GetNamespace())
		}
	}
	if !slices.Equal(creates, []string{moved}) {
		t.Fatalf("DynamoGraphDeployment created in namespaces %v, want [%s]", creates, moved)
	}
}
