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
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const runaiClusterComponent = "runai-cluster"

// TestRunaiLeavesDisableAICRKaiScheduler pins the one invariant that makes a
// Run:ai leaf installable: the runai-cluster chart bundles its own KAI
// Scheduler, which ships the same CRDs and PriorityClasses as AICR's
// kai-scheduler, so the leaf must carry kai-scheduler disabled rather than
// absent (absent would break every dependencyRef on it) and must carry
// runai-cluster from the registry's NGC coordinates. A base-chain change that
// re-enables kai-scheduler, or a mixin refactor that drops the override, fails
// here instead of at helm install time with a CRD ownership conflict.
func TestRunaiLeavesDisableAICRKaiScheduler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		leaf     string
		criteria func() *Criteria
	}{
		{
			name: "eks ubuntu",
			leaf: "h100-eks-ubuntu-training-runai",
			criteria: func() *Criteria {
				c := NewCriteria()
				c.Service = CriteriaServiceEKS
				c.Accelerator = CriteriaAcceleratorH100
				c.OS = CriteriaOSUbuntu
				c.Intent = CriteriaIntentTraining
				c.Platform = CriteriaPlatformRunai
				return c
			},
		},
		{
			name: "gke cos",
			leaf: "h100-gke-cos-training-runai",
			criteria: func() *Criteria {
				c := NewCriteria()
				c.Service = CriteriaServiceGKE
				c.Accelerator = CriteriaAcceleratorH100
				c.OS = CriteriaOSCOS
				c.Intent = CriteriaIntentTraining
				c.Platform = CriteriaPlatformRunai
				return c
			},
		},
		{
			name:     "eks ubuntu inference",
			leaf:     "h100-eks-ubuntu-inference-runai",
			criteria: runaiInferenceLeafCriteria()["h100-eks-ubuntu-inference-runai"],
		},
		{
			name:     "gke cos inference",
			leaf:     "h100-gke-cos-inference-runai",
			criteria: runaiInferenceLeafCriteria()["h100-gke-cos-inference-runai"],
		},
	}

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	runaiCfg := registry.Get(runaiClusterComponent)
	if runaiCfg == nil {
		t.Fatalf("registry has no %q component", runaiClusterComponent)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), tt.criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, tt.leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, tt.leaf)
			}

			kai := result.GetComponentRef("kai-scheduler")
			if kai == nil {
				t.Fatal("kai-scheduler is absent; it must be present and disabled so dependencyRefs on it still resolve")
			}
			if kai.IsDeployable() {
				t.Error("kai-scheduler is enabled; runai-cluster bundles its own KAI Scheduler and the two cannot coexist")
			}
			if slices.Contains(result.DeploymentOrder, "kai-scheduler") {
				t.Errorf("kai-scheduler is in deploymentOrder %v although disabled", result.DeploymentOrder)
			}

			runai := result.GetComponentRef(runaiClusterComponent)
			if runai == nil {
				t.Fatalf("%s is absent from the resolved recipe", runaiClusterComponent)
			}
			if !runai.IsDeployable() {
				t.Errorf("%s is disabled", runaiClusterComponent)
			}
			if runai.Source != runaiCfg.Helm.DefaultRepository {
				t.Errorf("%s source = %q, want the registry's %q", runaiClusterComponent, runai.Source, runaiCfg.Helm.DefaultRepository)
			}
			if runai.Version != runaiCfg.Helm.DefaultVersion {
				t.Errorf("%s version = %q, want the registry's %q", runaiClusterComponent, runai.Version, runaiCfg.Helm.DefaultVersion)
			}
			if runai.Namespace != "runai" {
				t.Errorf("%s namespace = %q, want %q (the chart hardcodes it)", runaiClusterComponent, runai.Namespace, "runai")
			}
			if runai.HealthCheckAsserts == "" {
				t.Errorf("%s resolved without its health check inlined", runaiClusterComponent)
			}
		})
	}
}

// runaiInferenceLeafCriteria are the two inference coordinates that resolve to
// a Run:ai leaf.
func runaiInferenceLeafCriteria() map[string]func() *Criteria {
	return map[string]func() *Criteria{
		"h100-eks-ubuntu-inference-runai": func() *Criteria {
			c := NewCriteria()
			c.Service = CriteriaServiceEKS
			c.Accelerator = CriteriaAcceleratorH100
			c.OS = CriteriaOSUbuntu
			c.Intent = CriteriaIntentInference
			c.Platform = CriteriaPlatformRunai
			return c
		},
		"h100-gke-cos-inference-runai": func() *Criteria {
			c := NewCriteria()
			c.Service = CriteriaServiceGKE
			c.Accelerator = CriteriaAcceleratorH100
			c.OS = CriteriaOSCOS
			c.Intent = CriteriaIntentInference
			c.Platform = CriteriaPlatformRunai
			return c
		},
	}
}

// TestRunaiInferenceLeavesCarryServingStack pins what makes a Run:ai leaf
// usable for inference: the three things its inference workload types run on
// are present and enabled with the shared values files, in the namespaces the
// Run:ai operator looks two of them up in. LeaderWorkerSet carries distributed
// inference, Knative Serving carries standard inference, and the NIM operator
// carries NIM services (#3918).
//
// The deployment order is part of it. The KnativeServing resource needs the
// operator's CRD. The NIM operator decides at start whether to watch
// LeaderWorkerSet objects, by whether the CRD exists then. runai-cluster comes
// after lws and knative-serving so its first reconcile reports both available.
func TestRunaiInferenceLeavesCarryServingStack(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}

	serving := []struct {
		component string
		namespace string
	}{
		{"lws", lwsNamespace},
		{knativeOperatorComponent, "knative-operator"},
		{knativeServingComponent, knativeServingNamespace},
		{"k8s-nim-operator", "nvidia-nim"},
	}
	wantDeps := map[string][]string{
		knativeServingComponent: {knativeOperatorComponent},
		"k8s-nim-operator":      {"lws"},
		runaiClusterComponent:   {"lws", knativeServingComponent},
	}
	wantOrder := [][2]string{
		{knativeOperatorComponent, knativeServingComponent},
		{"lws", "k8s-nim-operator"},
		{"lws", runaiClusterComponent},
		{knativeServingComponent, runaiClusterComponent},
	}

	for leaf, criteria := range runaiInferenceLeafCriteria() {
		t.Run(leaf, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, leaf)
			}

			for _, want := range serving {
				cfg := registry.Get(want.component)
				if cfg == nil {
					t.Fatalf("registry has no %q component", want.component)
				}
				ref := result.GetComponentRef(want.component)
				if ref == nil {
					t.Errorf("%s is absent from the resolved recipe", want.component)
					continue
				}
				if !ref.IsEnabled() {
					t.Errorf("%s is disabled", want.component)
				}
				if ref.Namespace != want.namespace {
					t.Errorf("%s namespace = %q, want %q", want.component, ref.Namespace, want.namespace)
				}
				if wantValues := "components/" + want.component + "/values.yaml"; ref.ValuesFile != wantValues {
					t.Errorf("%s valuesFile = %q, want %q (values are never discovered by name)",
						want.component, ref.ValuesFile, wantValues)
				}
				if ref.Version != cfg.Helm.DefaultVersion {
					t.Errorf("%s version = %q, want the registry's %q", want.component, ref.Version, cfg.Helm.DefaultVersion)
				}
				if ref.HealthCheckAsserts == "" {
					t.Errorf("%s resolved without its health check inlined", want.component)
				}
			}

			for component, deps := range wantDeps {
				ref := result.GetComponentRef(component)
				if ref == nil {
					t.Errorf("%s is absent from the resolved recipe", component)
					continue
				}
				for _, dep := range deps {
					if !slices.Contains(ref.DependencyRefs, dep) {
						t.Errorf("%s dependencyRefs = %v, want it to include %s", component, ref.DependencyRefs, dep)
					}
				}
			}

			for _, pair := range wantOrder {
				before := slices.Index(result.DeploymentOrder, pair[0])
				after := slices.Index(result.DeploymentOrder, pair[1])
				if before < 0 || after < 0 || before >= after {
					t.Errorf("deploymentOrder %v does not place %s before %s", result.DeploymentOrder, pair[0], pair[1])
				}
			}
		})
	}
}

// TestRunaiInferenceLeavesTurnOffNIMAdmissionWebhook pins the override that
// lets Run:ai create NIM services. Run:ai 3.0.26 composes every NIMService
// with metrics.enabled: true and an empty serviceMonitor, which the NIM
// operator's validating webhook rejects, so with the webhook on (the
// component's default in AICR) a NIM service submitted through Run:ai is
// never created. Dropping the override fails here instead of on a cluster.
// Remove the override and this test together once Run:ai fills serviceMonitor.
func TestRunaiInferenceLeavesTurnOffNIMAdmissionWebhook(t *testing.T) {
	t.Parallel()

	for leaf, criteria := range runaiInferenceLeafCriteria() {
		t.Run(leaf, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, leaf)
			}

			ref := result.GetComponentRef("k8s-nim-operator")
			if ref == nil {
				t.Fatal("k8s-nim-operator is absent from the resolved recipe")
			}
			if !ref.IsEnabled() {
				t.Error("k8s-nim-operator is disabled; only its admission webhook should be off")
			}

			var current any = ref.Overrides
			for _, key := range []string{"operator", "admissionController", "enabled"} {
				m, ok := current.(map[string]any)
				if !ok {
					t.Fatalf("k8s-nim-operator overrides = %v, want operator.admissionController.enabled: false", ref.Overrides)
				}
				current = m[key]
			}
			if enabled, ok := current.(bool); !ok || enabled {
				t.Errorf("k8s-nim-operator override operator.admissionController.enabled = %v, want false: "+
					"the webhook rejects the NIMService Run:ai composes", current)
			}
		})
	}
}

// TestRunaiPlatformNeedsAMatchingLeaf guards the other side of the coverage
// contract in RELEASE.md: platform=runai is a recognized enum value, and a
// coordinate it has no leaf for must still fail resolution naming the gap
// rather than silently fall back to the platform-neutral training recipe.
func TestRunaiPlatformNeedsAMatchingLeaf(t *testing.T) {
	t.Parallel()

	c := NewCriteria()
	c.Service = CriteriaServiceAKS
	c.Accelerator = CriteriaAcceleratorH100
	c.OS = CriteriaOSUbuntu
	c.Intent = CriteriaIntentTraining
	c.Platform = CriteriaPlatformRunai

	result, err := NewBuilder().BuildFromCriteria(context.Background(), c)
	if err == nil {
		t.Fatalf("aks/h100/ubuntu/training/runai resolved to %v; no Run:ai leaf exists for AKS", result.Metadata.AppliedOverlays)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if want := "no recipe provides platform 'runai'"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), want)
	}
}

// Run:ai's documented taint for a faulty GPU node, and the values path of the
// tolerations Run:ai's gpu-fractioning DaemonSets (fractiond, mpsd) run with.
const (
	runaiGPUFaultTaintKey    = "runai/gpu-fault"
	runaiGPUFaultTaintValue  = "true"
	runaiGPUFaultTaintEffect = "NoSchedule"
)

var runaiDaemonTolerationsPath = []string{"kai-resource-management", "kai-scheduler", "gpu-fractioning", "daemonTolerations"}

// lookupValueAtPath walks nested maps along path and reports whether it
// resolved, where valueAtPath fails the test on a missing key.
func lookupValueAtPath(values map[string]any, path ...string) (any, bool) {
	var current any = values
	for _, key := range path {
		m, isMap := current.(map[string]any)
		if !isMap {
			return nil, false
		}
		if current, isMap = m[key]; !isMap {
			return nil, false
		}
	}
	return current, true
}

// toleratesRunaiGPUFaultTaint reports whether a toleration, as Helm values
// carry it, matches runai/gpu-fault=true:NoSchedule.
func toleratesRunaiGPUFaultTaint(toleration map[string]any) bool {
	key, _ := toleration["key"].(string)
	operator, _ := toleration["operator"].(string)
	value, _ := toleration["value"].(string)
	effect, _ := toleration["effect"].(string)
	if effect != "" && effect != runaiGPUFaultTaintEffect {
		return false
	}
	switch operator {
	case "", "Equal":
		return key == runaiGPUFaultTaintKey && value == runaiGPUFaultTaintValue
	case "Exists":
		return key == "" || key == runaiGPUFaultTaintKey
	default:
		return false
	}
}

func TestToleratesRunaiGPUFaultTaint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		toleration map[string]any
		want       bool
	}{
		{"tolerate-all", map[string]any{"operator": "Exists"}, true},
		{"keyed exists", map[string]any{"key": runaiGPUFaultTaintKey, "operator": "Exists", "effect": "NoSchedule"}, true},
		{"keyed equal", map[string]any{"key": runaiGPUFaultTaintKey, "operator": "Equal", "value": "true"}, true},
		{"omitted operator", map[string]any{"key": runaiGPUFaultTaintKey, "value": "true"}, true},
		{"unknown operator", map[string]any{"key": runaiGPUFaultTaintKey, "operator": "EqualTypo", "value": "true"}, false},
		{"other value", map[string]any{"key": runaiGPUFaultTaintKey, "operator": "Equal", "value": "false"}, false},
		{"other effect", map[string]any{"key": runaiGPUFaultTaintKey, "operator": "Exists", "effect": "NoExecute"}, false},
		{"other key", map[string]any{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := toleratesRunaiGPUFaultTaint(tt.toleration); got != tt.want {
				t.Errorf("toleratesRunaiGPUFaultTaint(%v) = %v, want %v", tt.toleration, got, tt.want)
			}
		})
	}
}

// TestRunaiLeavesQuarantineAppliesGPUFaultTaint pins the three values that
// together keep one quarantined node from marking a Run:ai cluster's GPU
// stack unavailable. Run:ai counts a gpu-fractioning daemon as missing on any
// node its DaemonSet is expected on, and a cordon does not take a node out of
// a DaemonSet; an untolerated NoSchedule taint does. So every fault-quarantine
// rule set that cordons also applies runai/gpu-fault=true:NoSchedule, the
// gpu-fractioning daemons do not tolerate it, and the GPU Operator's operands
// do, since one left misscheduled stops every driver upgrade (#3357).
//
// The parents of the Run:ai leaves are checked for the absence of all three,
// so the alignment stays on the leaves that install Run:ai.
func TestRunaiLeavesQuarantineAppliesGPUFaultTaint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		leaf     string
		intent   CriteriaIntentType
		platform CriteriaPlatformType
		service  CriteriaServiceType
		os       CriteriaOSType
		aligned  bool
	}{
		{"eks ubuntu training runai", "h100-eks-ubuntu-training-runai", CriteriaIntentTraining, CriteriaPlatformRunai, CriteriaServiceEKS, CriteriaOSUbuntu, true},
		{"gke cos training runai", "h100-gke-cos-training-runai", CriteriaIntentTraining, CriteriaPlatformRunai, CriteriaServiceGKE, CriteriaOSCOS, true},
		{"eks ubuntu inference runai", "h100-eks-ubuntu-inference-runai", CriteriaIntentInference, CriteriaPlatformRunai, CriteriaServiceEKS, CriteriaOSUbuntu, true},
		{"gke cos inference runai", "h100-gke-cos-inference-runai", CriteriaIntentInference, CriteriaPlatformRunai, CriteriaServiceGKE, CriteriaOSCOS, true},
		{"eks ubuntu training parent", "h100-eks-ubuntu-training", CriteriaIntentTraining, CriteriaPlatformAny, CriteriaServiceEKS, CriteriaOSUbuntu, false},
		{"gke cos training parent", "h100-gke-cos-training", CriteriaIntentTraining, CriteriaPlatformAny, CriteriaServiceGKE, CriteriaOSCOS, false},
		{"eks ubuntu inference parent", "h100-eks-ubuntu-inference", CriteriaIntentInference, CriteriaPlatformAny, CriteriaServiceEKS, CriteriaOSUbuntu, false},
		{"gke cos inference parent", "h100-gke-cos-inference", CriteriaIntentInference, CriteriaPlatformAny, CriteriaServiceGKE, CriteriaOSCOS, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewCriteria()
			c.Service = tt.service
			c.Accelerator = CriteriaAcceleratorH100
			c.OS = tt.os
			c.Intent = tt.intent
			c.Platform = tt.platform
			result, err := NewBuilder().BuildFromCriteria(context.Background(), c)
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, tt.leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, tt.leaf)
			}
			componentValues := func(name string) map[string]any {
				t.Helper()
				ref := result.GetComponentRef(name)
				if ref == nil {
					t.Fatalf("%s is absent from the resolved recipe", name)
				}
				values, err := GetComponentValuesWithContext(context.Background(), nil, ref)
				if err != nil {
					t.Fatalf("GetComponentValuesWithContext(%s): %v", name, err)
				}
				return values
			}

			sentinel := componentValues("nvsentinel")
			rawRuleSets, set := lookupValueAtPath(sentinel, "fault-quarantine", "ruleSets")
			gpuOperator := componentValues("gpu-operator")
			rawOperands, _ := lookupValueAtPath(gpuOperator, "daemonsets", "tolerations")
			operands, _ := rawOperands.([]any)
			operandsTolerate := slices.ContainsFunc(operands, func(item any) bool {
				toleration, _ := item.(map[string]any)
				return toleration["key"] == runaiGPUFaultTaintKey && toleratesRunaiGPUFaultTaint(toleration)
			})

			if !tt.aligned {
				if set {
					t.Errorf("fault-quarantine.ruleSets is set on %s; only a leaf that installs Run:ai restates the chart's list", tt.leaf)
				}
				if operandsTolerate {
					t.Errorf("gpu-operator daemonsets.tolerations names %s on %s, which installs no Run:ai", runaiGPUFaultTaintKey, tt.leaf)
				}
				return
			}

			ruleSets, _ := rawRuleSets.([]any)
			cordoning := 0
			for i, item := range ruleSets {
				ruleSet, _ := item.(map[string]any)
				shouldCordon, _ := lookupValueAtPath(ruleSet, "cordon", "shouldCordon")
				taint, _ := ruleSet["taint"].(map[string]any)
				applies := taint["key"] == runaiGPUFaultTaintKey
				if shouldCordon != true {
					if applies {
						t.Errorf("ruleSets[%d] %q applies %s without cordoning", i, ruleSet["name"], runaiGPUFaultTaintKey)
					}
					continue
				}
				cordoning++
				if !applies || taint["value"] != runaiGPUFaultTaintValue || taint["effect"] != runaiGPUFaultTaintEffect {
					t.Errorf("ruleSets[%d] %q cordons with taint %v, want %s=%s:%s", i, ruleSet["name"], taint,
						runaiGPUFaultTaintKey, runaiGPUFaultTaintValue, runaiGPUFaultTaintEffect)
				}
			}
			if cordoning == 0 {
				t.Errorf("fault-quarantine.ruleSets has no rule set that cordons (%d rule sets); the taint is applied nowhere", len(ruleSets))
			}

			if !operandsTolerate {
				t.Errorf("gpu-operator daemonsets.tolerations %v has no keyed toleration for %s; an operand left "+
					"misscheduled on a quarantined node stops every driver upgrade", operands, runaiGPUFaultTaintKey)
			}
			// A leaf list replaces its parent's, so the leaf must restate every
			// entry the parent resolves to, whole: a changed effect or a new
			// parent entry is as much a drop as a missing key.
			parentCriteria := *c
			parentCriteria.Platform = CriteriaPlatformAny
			parent, parentErr := NewBuilder().BuildFromCriteria(context.Background(), &parentCriteria)
			if parentErr != nil {
				t.Fatalf("BuildFromCriteria(parent): %v", parentErr)
			}
			if slices.Contains(parent.Metadata.AppliedOverlays, tt.leaf) {
				t.Fatalf("parent criteria resolved to %v, which still includes %s", parent.Metadata.AppliedOverlays, tt.leaf)
			}
			parentRef := parent.GetComponentRef("gpu-operator")
			if parentRef == nil {
				t.Fatal("gpu-operator is absent from the parent's resolved recipe")
			}
			parentValues, valuesErr := GetComponentValuesWithContext(context.Background(), nil, parentRef)
			if valuesErr != nil {
				t.Fatalf("GetComponentValuesWithContext(parent gpu-operator): %v", valuesErr)
			}
			rawParentOperands, _ := lookupValueAtPath(parentValues, "daemonsets", "tolerations")
			parentOperands, _ := rawParentOperands.([]any)
			if len(parentOperands) == 0 {
				t.Fatal("the parent resolves no gpu-operator daemonsets.tolerations; this check compares against nothing")
			}
			for _, want := range parentOperands {
				kept := slices.ContainsFunc(operands, func(item any) bool { return reflect.DeepEqual(item, want) })
				if !kept {
					t.Errorf("gpu-operator daemonsets.tolerations %v does not restate the parent's entry %v, which a leaf list replaces", operands, want)
				}
			}
			if want := len(parentOperands) + 1; len(operands) != want {
				t.Errorf("gpu-operator daemonsets.tolerations has %d entries %v, want the parent's %d plus one for %s",
					len(operands), operands, len(parentOperands), runaiGPUFaultTaintKey)
			}

			rawDaemons, _ := lookupValueAtPath(componentValues(runaiClusterComponent), runaiDaemonTolerationsPath...)
			daemons, _ := rawDaemons.([]any)
			if len(daemons) == 0 {
				t.Fatalf("%s sets no %s; the chart's default is no longer pinned", runaiClusterComponent,
					strings.Join(runaiDaemonTolerationsPath, "."))
			}
			for _, item := range daemons {
				if toleration, _ := item.(map[string]any); toleratesRunaiGPUFaultTaint(toleration) {
					t.Errorf("%s daemon toleration %v tolerates %s, so the taint no longer takes a faulty node out of "+
						"the gpu-fractioning DaemonSets", runaiClusterComponent, toleration, runaiGPUFaultTaintKey)
				}
			}
		})
	}
}
