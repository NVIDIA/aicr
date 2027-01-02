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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

func TestLoadComponentRegistry(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	if registry == nil {
		t.Fatal("registry is nil")
	}

	if registry.Count() == 0 {
		t.Error("registry has no components")
	}

	t.Logf("loaded %d components from registry", registry.Count())
}

func TestComponentRegistry_Validate(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	errs := registry.Validate()
	if len(errs) > 0 {
		for _, e := range errs {
			t.Errorf("validation error: %v", e)
		}
	}
}

// TestComponentRegistry_RequiresHealthCheck enforces issue #1223's contract:
// every component in recipes/registry.yaml MUST declare
// healthCheck.assertFile, and that path MUST resolve through the data
// provider to a readable file. Together with
// TestValidateTestReadOnly_RegistryContent in pkg/chainsaw —
// which separately validates that every file the registry points at
// passes the read-only allowlist — this closes the registry-side half
// of the contract that #1220 introduced at runtime: deployment-phase
// chainsaw assertions are only ever driven by registry-declared,
// allowlist-compliant content.
//
// Surface is lint-time (this Go test under `make qualify`) rather than
// load-time (rejecting at `aicr recipe`). Two reasons: (1) catches the
// violation at PR review, before any operator runs `aicr`; (2) external
// `--data` overlays may add components that an in-process registry
// merge sees but aren't subject to this contract — only the in-tree
// `recipes/registry.yaml` is. The embedded registry is the source of
// truth for this assertion.
func TestComponentRegistry_RequiresHealthCheck(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}
	provider := defaultEmbeddedProvider

	for _, comp := range registry.Components {
		t.Run(comp.Name, func(t *testing.T) {
			if comp.HealthCheck.AssertFile == "" {
				t.Errorf("component %q must declare healthCheck.assertFile in recipes/registry.yaml "+
					"and ship the corresponding recipes/checks/%s/health-check.yaml — see #1223 "+
					"and pkg/chainsaw/allowlist.go for the read-only allowlist contract",
					comp.Name, comp.Name)
				return
			}
			// Verify the path resolves through the same data provider that
			// hydration uses at recipe-resolution time (pkg/recipe/
			// metadata_store.go:hydrateHealthCheckAsserts). An embedded
			// read is in-memory and instantaneous; no timeout needed.
			data, err := provider.ReadFile(context.Background(), comp.HealthCheck.AssertFile)
			if err != nil {
				t.Errorf("component %q assertFile %q is unreadable through the embedded data provider: %v",
					comp.Name, comp.HealthCheck.AssertFile, err)
				return
			}
			if len(data) == 0 {
				t.Errorf("component %q assertFile %q is empty", comp.Name, comp.HealthCheck.AssertFile)
			}
		})
	}
}

func TestComponentRegistry_RequiredFields(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	for _, comp := range registry.Components {
		t.Run(comp.Name, func(t *testing.T) {
			if comp.Name == "" {
				t.Error("name is required")
			}
			if comp.DisplayName == "" {
				t.Error("displayName is required")
			}
			// At least one valueOverrideKey should be defined
			if len(comp.ValueOverrideKeys) == 0 {
				t.Error("at least one valueOverrideKey is recommended")
			}
		})
	}
}

func TestComponentRegistry_UniqueNames(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	seen := make(map[string]bool)
	for _, comp := range registry.Components {
		if seen[comp.Name] {
			t.Errorf("duplicate component name: %s", comp.Name)
		}
		seen[comp.Name] = true
	}
}

func TestComponentRegistry_UniqueOverrideKeys(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	overrideKeys := make(map[string]string) // key -> component name
	for _, comp := range registry.Components {
		for _, key := range comp.ValueOverrideKeys {
			if existing, ok := overrideKeys[key]; ok {
				t.Errorf("duplicate valueOverrideKey %q: used by both %s and %s", key, existing, comp.Name)
			}
			overrideKeys[key] = comp.Name
		}
	}
}

func TestComponentRegistry_Get(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	tests := []struct {
		name    string
		wantNil bool
	}{
		{"gpu-operator", false},
		{"cert-manager", false},
		{"nodewright-operator", false},
		{"nvsentinel", false},
		{"network-operator", false},
		{"nvidia-dra-driver-gpu", false},
		{"nonexistent-component", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comp := registry.Get(tt.name)
			if tt.wantNil && comp != nil {
				t.Errorf("expected nil for %s, got %+v", tt.name, comp)
			}
			if !tt.wantNil && comp == nil {
				t.Errorf("expected component for %s, got nil", tt.name)
			}
		})
	}
}

func TestComponentRegistry_GetByOverrideKey(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	tests := []struct {
		key      string
		wantName string
		wantNil  bool
	}{
		{"gpuoperator", "gpu-operator", false},
		{"gpu-operator", "gpu-operator", false},
		{"certmanager", "cert-manager", false},
		{"nodewright", "nodewright-operator", false},
		{"nv-sentinel", "nvsentinel", false},
		{"dradriver", "nvidia-dra-driver-gpu", false},
		{"networkoperator", "network-operator", false},
		{"nonexistent", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			comp := registry.GetByOverrideKey(tt.key)
			if tt.wantNil {
				if comp != nil {
					t.Errorf("expected nil for %s, got %s", tt.key, comp.Name)
				}
			} else {
				if comp == nil {
					t.Errorf("expected component for %s, got nil", tt.key)
				} else if comp.Name != tt.wantName {
					t.Errorf("expected %s for key %s, got %s", tt.wantName, tt.key, comp.Name)
				}
			}
		})
	}
}

func TestComponentRegistry_NodeSchedulingPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Test gpu-operator has all scheduling paths
	gpuOp := registry.Get("gpu-operator")
	if gpuOp == nil {
		t.Fatal("gpu-operator not found in registry")
	}

	if len(gpuOp.GetSystemNodeSelectorPaths()) == 0 {
		t.Error("gpu-operator should have system node selector paths")
	}
	if len(gpuOp.GetSystemTolerationPaths()) == 0 {
		t.Error("gpu-operator should have system toleration paths")
	}
	// gpu-operator has NO accelerated node selector paths by design: the chart and
	// ClusterPolicy CRD have no daemonsets.nodeSelector, so the route was removed
	// (#2474). The operator places operands via its own GFD/NFD deploy labels.
	if len(gpuOp.GetAcceleratedNodeSelectorPaths()) != 0 {
		t.Error("gpu-operator should have no accelerated node selector paths (daemonsets.nodeSelector does not exist)")
	}
	if len(gpuOp.GetAcceleratedTolerationPaths()) == 0 {
		t.Error("gpu-operator should have accelerated toleration paths")
	}

	// Verify specific paths exist
	sysSelectors := gpuOp.GetSystemNodeSelectorPaths()
	if !slices.Contains(sysSelectors, "operator.nodeSelector") {
		t.Error("gpu-operator should have 'operator.nodeSelector' in system node selector paths")
	}
}

// TestComponentRegistry_K8sAIBOMContract pins the k8s-aibom registry
// properties that encode *intent* — the ones a rename, a reshuffle, or a
// well-meaning cleanup would silently break without any other test noticing.
//
// It deliberately does NOT restate the chart repository, chart name, version,
// or namespace. Those are verbatim copies of recipes/registry.yaml with no
// independent source of truth, so asserting them detects nothing and turns
// every routine chart bump into a two-file edit. Version drift specifically is
// already gated by TestCommittedBOMVersionsMatchRegistry, which compares the
// registry pin against the committed BOM.
func TestComponentRegistry_K8sAIBOMContract(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	component := registry.Get("k8s-aibom")
	if component == nil {
		t.Fatal("k8s-aibom not found in registry")
	}

	// The chart ships its CRDs under crds/ AND renders AIBOMControllerConfig
	// from templates/, so helm-diff cannot resolve that CR on a fresh cluster.
	// Losing this flag produces a Helmfile release without
	// disableValidation: true, which fails only at deploy time on a clean
	// cluster — far from the change that caused it.
	if !component.HasSelfRefCRDs {
		t.Error("hasSelfRefCRDs must be enabled: the chart renders a CR whose CRD it also ships")
	}
	// Renaming or dropping the check file turns the component's deployment
	// gate into a no-op; the generic RequiresHealthCheck test proves *a* file
	// resolves, this proves it is still the k8s-aibom one.
	if component.HealthCheck.AssertFile != "checks/k8s-aibom/health-check.yaml" {
		t.Errorf("health check = %q", component.HealthCheck.AssertFile)
	}

	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{name: "override keys", got: component.ValueOverrideKeys, want: []string{"k8saibom", "aibom"}},
		{name: "system node selectors", got: component.GetSystemNodeSelectorPaths(), want: []string{"nodeSelector"}},
		{name: "system tolerations", got: component.GetSystemTolerationPaths(), want: []string{"tolerations"}},
		{name: "accelerated node selectors", got: component.GetAcceleratedNodeSelectorPaths(), want: nil},
		{name: "accelerated tolerations", got: component.GetAcceleratedTolerationPaths(), want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !slices.Equal(tt.got, tt.want) {
				t.Errorf("got %v, want %v", tt.got, tt.want)
			}
		})
	}
}

// TestKubeflowTrainerValues_UseJobSetInstallCondition pins AICR's values key to
// the dependency condition exposed by the upstream Kubeflow Trainer chart.
// Chart v2.2.0 gates its JobSet subchart on jobset.install; jobset.enabled is
// ignored by Helm and would make the documented opt-out ineffective.
func TestKubeflowTrainerValues_UseJobSetInstallCondition(t *testing.T) {
	const valuesPath = "components/kubeflow-trainer/values.yaml"
	content, err := GetEmbeddedFS().ReadFile(valuesPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", valuesPath, err)
	}

	var values map[string]any
	if err := yaml.Unmarshal(content, &values); err != nil {
		t.Fatalf("failed to parse %s: %v", valuesPath, err)
	}
	jobSet, ok := values["jobset"].(map[string]any)
	if !ok {
		t.Fatalf("%s jobset = %T, want map[string]any", valuesPath, values["jobset"])
	}
	install, ok := jobSet["install"].(bool)
	if !ok || !install {
		t.Errorf("%s jobset.install = %v, want true", valuesPath, jobSet["install"])
	}
	if _, exists := jobSet["enabled"]; exists {
		t.Errorf("%s must not set ignored key jobset.enabled", valuesPath)
	}
}

func TestComponentRegistry_SlinkySlurmOperator_NodeSchedulingPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	slurmOperator := registry.Get("slinky-slurm-operator")
	if slurmOperator == nil {
		t.Fatal("slinky-slurm-operator not found in registry")
	}

	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{
			name: "system node selectors",
			got:  slurmOperator.GetSystemNodeSelectorPaths(),
			want: []string{"operator.nodeSelector", "webhook.nodeSelector"},
		},
		{
			name: "system tolerations",
			got:  slurmOperator.GetSystemTolerationPaths(),
			want: []string{"operator.tolerations", "webhook.tolerations"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !slices.Equal(tt.got, tt.want) {
				t.Errorf("slinky-slurm-operator %s = %v, want %v", tt.name, tt.got, tt.want)
			}
		})
	}
}

func TestComponentRegistry_SlinkySlurmChartVersions(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	const wantVersion = "1.2.6"
	for _, name := range []string{
		"slinky-slurm-operator-crds",
		"slinky-slurm-operator",
		"slinky-slurm",
	} {
		t.Run(name, func(t *testing.T) {
			component := registry.Get(name)
			if component == nil {
				t.Fatalf("%s not found in registry", name)
			}
			if component.Helm.DefaultVersion != wantVersion {
				t.Errorf("%s chart version = %q, want %q", name, component.Helm.DefaultVersion, wantVersion)
			}
		})
	}
}

func TestComponentRegistry_SlinkySlurmSharedStorageClassPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}
	slurm := registry.Get("slinky-slurm")
	if slurm == nil {
		t.Fatal("slinky-slurm not found in registry")
	}
	want := []string{
		"storage.home.storageClassName",
		"storage.data.storageClassName",
	}
	if got := slurm.GetSharedStorageClassPaths(); !slices.Equal(got, want) {
		t.Errorf("shared storage class paths = %v, want %v", got, want)
	}
	if overlap := slices.ContainsFunc(slurm.GetStorageClassPaths(), func(path string) bool {
		return slices.Contains(want, path)
	}); overlap {
		t.Errorf("shared storage paths must not overlap generic storageClassPaths: %v", slurm.GetStorageClassPaths())
	}
}

// Pins the `slinky` map-key choice for slinky-slurm on both sides:
// the registry's nodeScheduling paths AND components/slinky-slurm/
// values.yaml must reference the same key, or injected tolerations
// land on a non-existent map entry.
func TestComponentRegistry_SlinkySlurm_NodeSchedulingPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	slurmCluster := registry.Get("slinky-slurm")
	if slurmCluster == nil {
		t.Fatal("slinky-slurm not found in registry")
	}

	wantSysToleration := []string{
		"controller.podSpec.tolerations",
		"restapi.podSpec.tolerations",
		"loginsets.slinky.podSpec.tolerations",
		"accounting.podSpec.tolerations",
	}
	gotSysToleration := slurmCluster.GetSystemTolerationPaths()
	for _, p := range wantSysToleration {
		if !slices.Contains(gotSysToleration, p) {
			t.Errorf("slinky-slurm system toleration paths missing %q (got %v)", p, gotSysToleration)
		}
	}

	wantSysSelector := []string{
		"controller.podSpec.nodeSelector",
		"restapi.podSpec.nodeSelector",
		"loginsets.slinky.podSpec.nodeSelector",
		"accounting.podSpec.nodeSelector",
	}
	gotSysSelector := slurmCluster.GetSystemNodeSelectorPaths()
	for _, p := range wantSysSelector {
		if !slices.Contains(gotSysSelector, p) {
			t.Errorf("slinky-slurm system node selector paths missing %q (got %v)", p, gotSysSelector)
		}
	}

	// Regression guard: an unpinned controller/restapi/login/accounting pod
	// can land on a GPU node, whose zone then pins the StatefulSet's PVC and
	// strands a later reschedule onto the correct system-node pool. This
	// must stay a bundle-time failure, not a silent no-op, if
	// requireNodeSelector is ever dropped from the registry entry.
	if !slurmCluster.RequireSystemNodeSelector() {
		t.Error("slinky-slurm nodeScheduling.system.requireNodeSelector must stay true (see registry.yaml comment)")
	}

	gotAccelSelector := slurmCluster.GetAcceleratedNodeSelectorPaths()
	if !slices.Contains(gotAccelSelector, "nodesets.slinky.podSpec.nodeSelector") {
		t.Errorf("slinky-slurm accelerated node selector paths missing %q (got %v)",
			"nodesets.slinky.podSpec.nodeSelector", gotAccelSelector)
	}
	// Regression guard: an unpinned NodeSet/worker pod can land on a
	// non-GPU node and strand a later reschedule onto the accelerated pool
	// the same way.
	if !slurmCluster.RequireAcceleratedNodeSelector() {
		t.Error("slinky-slurm nodeScheduling.accelerated.requireNodeSelector must stay true (see registry.yaml comment)")
	}
	gotAccelToleration := slurmCluster.GetAcceleratedTolerationPaths()
	if !slices.Contains(gotAccelToleration, "nodesets.slinky.podSpec.tolerations") {
		t.Errorf("slinky-slurm accelerated toleration paths missing %q (got %v)",
			"nodesets.slinky.podSpec.tolerations", gotAccelToleration)
	}

	const valuesPath = "components/slinky-slurm/values.yaml"
	content, err := GetEmbeddedFS().ReadFile(valuesPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", valuesPath, err)
	}
	var values struct {
		Nodesets  map[string]any `yaml:"nodesets"`
		Loginsets map[string]any `yaml:"loginsets"`
	}
	if err := yaml.Unmarshal(content, &values); err != nil {
		t.Fatalf("failed to parse %s: %v", valuesPath, err)
	}
	if _, ok := values.Nodesets["slinky"]; !ok {
		t.Errorf("%s must define nodesets.slinky to match the registry's "+
			"nodeScheduling paths (got nodesets keys: %v)", valuesPath, slices.Sorted(maps.Keys(values.Nodesets)))
	}
	if _, ok := values.Loginsets["slinky"]; !ok {
		t.Errorf("%s must define loginsets.slinky to match the registry's "+
			"nodeScheduling paths (got loginsets keys: %v)", valuesPath, slices.Sorted(maps.Keys(values.Loginsets)))
	}
}

func TestComponentRegistry_SlurmAccountingMariaDB_NodeSchedulingPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	mariaDB := registry.Get("slurm-accounting-mariadb")
	if mariaDB == nil {
		t.Fatal("slurm-accounting-mariadb not found in registry")
	}
	if got := mariaDB.GetSystemNodeSelectorPaths(); !slices.Contains(got, "mariadb.nodeSelector") {
		t.Errorf("slurm-accounting-mariadb system node selector paths missing %q (got %v)",
			"mariadb.nodeSelector", got)
	}
	if got := mariaDB.GetSystemTolerationPaths(); !slices.Contains(got, "mariadb.tolerations") {
		t.Errorf("slurm-accounting-mariadb system toleration paths missing %q (got %v)",
			"mariadb.tolerations", got)
	}
	// Regression guard: an unpinned mariadb pod can land on a GPU node and
	// strand a later reschedule the same way slinky-slurm's pods can. This
	// must stay a bundle-time failure, not a silent no-op, if
	// requireNodeSelector is ever dropped from the registry entry.
	if !mariaDB.RequireSystemNodeSelector() {
		t.Error("slurm-accounting-mariadb nodeScheduling.system.requireNodeSelector must stay true (see registry.yaml comment)")
	}
}

func TestComponentRegistry_KubePrometheusStack_NodeSchedulingPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	prom := registry.Get("kube-prometheus-stack")
	if prom == nil {
		t.Fatal("kube-prometheus-stack not found in registry")
	}
	if got := prom.GetSystemNodeSelectorPaths(); !slices.Contains(got, "prometheus.prometheusSpec.nodeSelector") {
		t.Errorf("kube-prometheus-stack system node selector paths missing %q (got %v)",
			"prometheus.prometheusSpec.nodeSelector", got)
	}
	if got := prom.GetSystemTolerationPaths(); !slices.Contains(got, "prometheus.prometheusSpec.tolerations") {
		t.Errorf("kube-prometheus-stack system toleration paths missing %q (got %v)",
			"prometheus.prometheusSpec.tolerations", got)
	}
}

func TestComponentRegistry_TaintStrPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Test nodewright-operator has taint string paths
	nodewrightOp := registry.Get("nodewright-operator")
	if nodewrightOp == nil {
		t.Fatal("nodewright-operator not found in registry")
	}

	taintStrPaths := nodewrightOp.GetAcceleratedTaintStrPaths()
	if len(taintStrPaths) == 0 {
		t.Error("nodewright-operator should have accelerated taint string paths")
	}

	// Verify specific path exists
	if !slices.Contains(taintStrPaths, "controllerManager.manager.env.runtimeRequiredTaint") {
		t.Error("nodewright-operator should have 'controllerManager.manager.env.runtimeRequiredTaint' in accelerated taint string paths")
	}

	// Test nodewright-operator has node count path (for --nodes bundle flag)
	nodeCountPaths := nodewrightOp.GetNodeCountPaths()
	if len(nodeCountPaths) == 0 {
		t.Error("nodewright-operator should have nodeCountPaths")
	}
	if !slices.Contains(nodeCountPaths, "estimatedNodeCount") {
		t.Error("nodewright-operator should have 'estimatedNodeCount' in nodeCountPaths")
	}
}

func TestComponentRegistry_WorkloadSelectorPaths(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Test nodewright-customizations has workload selector paths
	nodewrightCust := registry.Get("nodewright-customizations")
	if nodewrightCust == nil {
		t.Fatal("nodewright-customizations not found in registry")
	}

	workloadSelectorPaths := nodewrightCust.GetWorkloadSelectorPaths()
	if len(workloadSelectorPaths) == 0 {
		t.Error("nodewright-customizations should have workload selector paths")
	}

	// Verify specific path exists
	if !slices.Contains(workloadSelectorPaths, "workloadSelector") {
		t.Error("nodewright-customizations should have 'workloadSelector' in workload selector paths")
	}
}

func TestComponentRegistry_Validations(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Test nodewright-customizations has validations
	nodewrightCust := registry.Get("nodewright-customizations")
	if nodewrightCust == nil {
		t.Fatal("nodewright-customizations not found in registry")
	}

	validations := nodewrightCust.GetValidations()
	if len(validations) == 0 {
		t.Error("nodewright-customizations should have validations configured")
	}

	// Verify specific validations exist
	foundWorkloadSelector := false
	foundAcceleratedSelector := false
	var blockingAcceleratedSelector []string
	for _, v := range validations {
		if v.Function == "CheckWorkloadSelectorMissing" {
			foundWorkloadSelector = true
			if v.Severity != "info" {
				t.Errorf("CheckWorkloadSelectorMissing should have severity 'info', got %q", v.Severity)
			}
			if v.Conditions == nil {
				t.Error("CheckWorkloadSelectorMissing should have conditions")
			} else {
				intentValues, ok := v.Conditions["intent"]
				if !ok || !slices.Contains(intentValues, "training") {
					t.Error("CheckWorkloadSelectorMissing should have condition intent containing 'training'")
				}
			}
			if v.Message == "" {
				t.Error("CheckWorkloadSelectorMissing should have a message")
			}
		}
		// The GB300 entries are blocking and keyed on service + accelerator
		// rather than intent; the general entry below stays advisory.
		if v.Function == "CheckAcceleratedSelectorMissing" && v.Conditions["service"] != nil {
			blockingAcceleratedSelector = append(blockingAcceleratedSelector, v.Conditions["service"]...)
			if v.Severity != "error" {
				t.Errorf("CheckAcceleratedSelectorMissing for service %v should have severity 'error', got %q", v.Conditions["service"], v.Severity)
			}
			if len(v.Conditions["service"]) != 1 || !slices.Equal(v.Conditions["accelerator"], []string{"gb300"}) {
				t.Errorf("blocking CheckAcceleratedSelectorMissing conditions = %v, want one service and accelerator [gb300]", v.Conditions)
			}
			if v.Message == "" {
				t.Errorf("CheckAcceleratedSelectorMissing for service %v should have a message", v.Conditions["service"])
			}
			continue
		}
		if v.Function == "CheckAcceleratedSelectorMissing" {
			foundAcceleratedSelector = true
			if v.Severity != "info" {
				t.Errorf("CheckAcceleratedSelectorMissing should have severity 'info', got %q", v.Severity)
			}
			if v.Conditions == nil {
				t.Error("CheckAcceleratedSelectorMissing should have conditions")
			} else {
				intentValues, ok := v.Conditions["intent"]
				if !ok {
					t.Error("CheckAcceleratedSelectorMissing should have condition intent")
				} else {
					if !slices.Contains(intentValues, "training") {
						t.Error("CheckAcceleratedSelectorMissing should have condition intent containing 'training'")
					}
					if !slices.Contains(intentValues, "inference") {
						t.Error("CheckAcceleratedSelectorMissing should have condition intent containing 'inference'")
					}
				}
			}
			if v.Message == "" {
				t.Error("CheckAcceleratedSelectorMissing should have a message")
			}
		}
	}

	granule := slices.IndexFunc(validations, func(v ComponentValidationConfig) bool {
		return v.Function == "CheckGB300HostKernelGranule"
	})
	if granule < 0 {
		t.Fatal("nodewright-customizations should have CheckGB300HostKernelGranule validation")
	}
	if v := validations[granule]; v.Severity != "info" ||
		!slices.Equal(v.Conditions["service"], []string{"generic", "mistral", "oke"}) ||
		!slices.Equal(v.Conditions["accelerator"], []string{"gb300"}) {

		t.Errorf("CheckGB300HostKernelGranule = severity %q, conditions %v; want info, service [generic mistral oke], accelerator [gb300]",
			v.Severity, v.Conditions)
	}

	if !foundWorkloadSelector {
		t.Error("nodewright-customizations should have CheckWorkloadSelectorMissing validation")
	}
	if want := []string{"oke", "mistral"}; !slices.Equal(blockingAcceleratedSelector, want) {
		t.Errorf("blocking CheckAcceleratedSelectorMissing services = %v, want %v", blockingAcceleratedSelector, want)
	}
	if !foundAcceleratedSelector {
		t.Error("nodewright-customizations should have CheckAcceleratedSelectorMissing validation")
	}
}

func TestComponentRegistry_PathSyntax(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Validate path syntax (should be dot-notation)
	for _, comp := range registry.Components {
		allPaths := make([]string, 0,
			len(comp.GetSystemNodeSelectorPaths())+
				len(comp.GetSystemTolerationPaths())+
				len(comp.GetAcceleratedNodeSelectorPaths())+
				len(comp.GetAcceleratedTolerationPaths())+
				len(comp.GetNodeCountPaths()))
		allPaths = append(allPaths, comp.GetSystemNodeSelectorPaths()...)
		allPaths = append(allPaths, comp.GetSystemTolerationPaths()...)
		allPaths = append(allPaths, comp.GetAcceleratedNodeSelectorPaths()...)
		allPaths = append(allPaths, comp.GetAcceleratedTolerationPaths()...)
		allPaths = append(allPaths, comp.GetNodeCountPaths()...)

		for _, path := range allPaths {
			// Paths should not be empty
			if path == "" {
				t.Errorf("component %s has empty path", comp.Name)
				continue
			}
			// Paths should not start or end with a dot
			if strings.HasPrefix(path, ".") || strings.HasSuffix(path, ".") {
				t.Errorf("component %s has invalid path %q (should not start/end with dot)", comp.Name, path)
			}
			// Paths should not have consecutive dots
			if strings.Contains(path, "..") {
				t.Errorf("component %s has invalid path %q (consecutive dots)", comp.Name, path)
			}
		}
	}
}

func TestComponentRegistry_MatchesBaseRecipe(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	// Load base recipe via metadata store
	ctx := t.Context()
	store, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("failed to load metadata store: %v", err)
	}

	if store.Base == nil {
		t.Fatal("base recipe not loaded")
	}

	for _, ref := range store.Base.Spec.ComponentRefs {
		comp := registry.Get(ref.Name)
		if comp == nil {
			t.Errorf("component %s in base.yaml not found in registry", ref.Name)
		}
	}
}

func TestComponentRegistry_Names(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	names := registry.Names()
	if len(names) == 0 {
		t.Error("expected at least one component name")
	}

	// Verify expected components
	expected := []string{
		"gpu-operator",
		"cert-manager",
		"nodewright-operator",
		"nvsentinel",
		"network-operator",
		"nvidia-dra-driver-gpu",
	}

	for _, exp := range expected {
		if !slices.Contains(names, exp) {
			t.Errorf("expected component %s not found in registry.Names()", exp)
		}
	}
}

func TestComponentConfig_NilSafety(t *testing.T) {
	var nilComp *ComponentConfig

	// These should not panic
	if nilComp.GetSystemNodeSelectorPaths() != nil {
		t.Error("expected nil for nil component")
	}
	if nilComp.GetSystemTolerationPaths() != nil {
		t.Error("expected nil for nil component")
	}
	if nilComp.GetAcceleratedNodeSelectorPaths() != nil {
		t.Error("expected nil for nil component")
	}
	if nilComp.GetAcceleratedTolerationPaths() != nil {
		t.Error("expected nil for nil component")
	}
}

func TestComponentRegistry_NilSafety(t *testing.T) {
	var nilRegistry *ComponentRegistry

	// These should not panic
	if nilRegistry.Get("test") != nil {
		t.Error("expected nil for nil registry")
	}
	if nilRegistry.GetByOverrideKey("test") != nil {
		t.Error("expected nil for nil registry")
	}
	if nilRegistry.Names() != nil {
		t.Error("expected nil for nil registry")
	}
	if nilRegistry.Count() != 0 {
		t.Error("expected 0 for nil registry")
	}
}

func TestComponentRegistry_Validate_EdgeCases(t *testing.T) {
	t.Run("nil registry returns error", func(t *testing.T) {
		var nilRegistry *ComponentRegistry
		errs := nilRegistry.Validate()
		if len(errs) == 0 {
			t.Error("expected validation error for nil registry")
		}
	})

	t.Run("empty name validation", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "",
					DisplayName: "Test",
				},
			},
		}
		errs := registry.Validate()
		if len(errs) == 0 {
			t.Error("expected validation error for empty name")
		}
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), "name is required") {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected error about name being required")
		}
	})

	t.Run("empty displayName validation", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "test",
					DisplayName: "",
				},
			},
		}
		errs := registry.Validate()
		if len(errs) == 0 {
			t.Error("expected validation error for empty displayName")
		}
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), "displayName is required") {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected error about displayName being required")
		}
	})

	t.Run("duplicate component names", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{Name: "test", DisplayName: "Test 1"},
				{Name: "test", DisplayName: "Test 2"},
			},
		}
		errs := registry.Validate()
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), "duplicate component name") {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected error about duplicate component name")
		}
	})

	t.Run("duplicate override keys", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{Name: "comp1", DisplayName: "Comp 1", ValueOverrideKeys: []string{"shared-key"}},
				{Name: "comp2", DisplayName: "Comp 2", ValueOverrideKeys: []string{"shared-key"}},
			},
		}
		errs := registry.Validate()
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), "duplicate valueOverrideKey") {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected error about duplicate valueOverrideKey")
		}
	})

	t.Run("requireNodeSelector without nodeSelectorPaths is invalid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "comp1",
					DisplayName: "Comp 1",
					NodeScheduling: NodeSchedulingConfig{
						System: SchedulingPaths{RequireNodeSelector: true},
					},
				},
				{
					Name:        "comp2",
					DisplayName: "Comp 2",
					NodeScheduling: NodeSchedulingConfig{
						Accelerated: SchedulingPaths{RequireNodeSelector: true},
					},
				},
			},
		}
		errs := registry.Validate()
		wantSubstrings := []string{
			`component "comp1": nodeScheduling.system requires a node selector but nodeSelectorPaths is empty`,
			`component "comp2": nodeScheduling.accelerated requires a node selector but nodeSelectorPaths is empty`,
		}
		for _, want := range wantSubstrings {
			found := false
			for _, e := range errs {
				if strings.Contains(e.Error(), want) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected an error containing %q, got: %v", want, errs)
			}
		}
	})

	t.Run("requireNodeSelector with nodeSelectorPaths is valid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "comp1",
					DisplayName: "Comp 1",
					NodeScheduling: NodeSchedulingConfig{
						System: SchedulingPaths{
							RequireNodeSelector: true,
							NodeSelectorPaths:   []string{"controller.podSpec.nodeSelector"},
						},
					},
				},
			},
		}
		errs := registry.Validate()
		if len(errs) != 0 {
			t.Errorf("expected no validation errors, got: %v", errs)
		}
	})

	t.Run("requireNodeSelectorIfStorageClassSet without storage class paths is invalid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "comp1",
					DisplayName: "Comp 1",
					NodeScheduling: NodeSchedulingConfig{
						System: SchedulingPaths{
							RequireNodeSelectorIfStorageClassSet: true,
							NodeSelectorPaths:                    []string{"controller.podSpec.nodeSelector"},
						},
					},
				},
			},
		}
		errs := registry.Validate()
		want := `component "comp1": nodeScheduling.system.requireNodeSelectorIfStorageClassSet is true but the component has no storageClassPaths or sharedStorageClassPaths to condition on`
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected an error containing %q, got: %v", want, errs)
		}
	})

	t.Run("requireNodeSelectorIfStorageClassSet with storage class paths is valid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:              "comp1",
					DisplayName:       "Comp 1",
					StorageClassPaths: []string{"controller.storage.storageClassName"},
					NodeScheduling: NodeSchedulingConfig{
						System: SchedulingPaths{
							RequireNodeSelectorIfStorageClassSet: true,
							NodeSelectorPaths:                    []string{"controller.podSpec.nodeSelector"},
						},
					},
				},
			},
		}
		errs := registry.Validate()
		if len(errs) != 0 {
			t.Errorf("expected no validation errors, got: %v", errs)
		}
	})

	t.Run("requireNodeSelector and requireNodeSelectorIfStorageClassSet together is invalid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:              "comp1",
					DisplayName:       "Comp 1",
					StorageClassPaths: []string{"controller.storage.storageClassName"},
					NodeScheduling: NodeSchedulingConfig{
						System: SchedulingPaths{
							RequireNodeSelector:                  true,
							RequireNodeSelectorIfStorageClassSet: true,
							NodeSelectorPaths:                    []string{"controller.podSpec.nodeSelector"},
						},
					},
				},
			},
		}
		errs := registry.Validate()
		want := `component "comp1": nodeScheduling.system.requireNodeSelector and requireNodeSelectorIfStorageClassSet are mutually exclusive`
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected an error containing %q, got: %v", want, errs)
		}
	})

	t.Run("valid registry passes", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{Name: "comp1", DisplayName: "Comp 1", ValueOverrideKeys: []string{"c1"}},
				{Name: "comp2", DisplayName: "Comp 2", ValueOverrideKeys: []string{"c2"}},
			},
		}
		errs := registry.Validate()
		if len(errs) != 0 {
			t.Errorf("expected no validation errors, got: %v", errs)
		}
	})
}

func TestComponentRegistry_GetEmptyByName(t *testing.T) {
	registry := &ComponentRegistry{
		byName: nil, // Not initialized
	}

	// Should not panic and return nil
	result := registry.Get("test")
	if result != nil {
		t.Error("expected nil for registry with nil byName map")
	}
}

func TestComponentConfig_GetType(t *testing.T) {
	tests := []struct {
		name     string
		config   *ComponentConfig
		expected ComponentType
	}{
		{
			name:     "nil config returns Helm",
			config:   nil,
			expected: ComponentTypeHelm,
		},
		{
			name: "empty config returns Helm",
			config: &ComponentConfig{
				Name: "test",
			},
			expected: ComponentTypeHelm,
		},
		{
			name: "helm config returns Helm",
			config: &ComponentConfig{
				Name: "test",
				Helm: HelmConfig{
					DefaultRepository: "https://charts.example.com",
					DefaultChart:      "example/chart",
				},
			},
			expected: ComponentTypeHelm,
		},
		{
			name: "kustomize config returns Kustomize",
			config: &ComponentConfig{
				Name: "test",
				Kustomize: KustomizeConfig{
					DefaultSource: "https://github.com/example/repo",
				},
			},
			expected: ComponentTypeKustomize,
		},
		{
			name: "kustomize with path and tag returns Kustomize",
			config: &ComponentConfig{
				Name: "test",
				Kustomize: KustomizeConfig{
					DefaultSource: "https://github.com/example/repo",
					DefaultPath:   "deploy/production",
					DefaultTag:    "v1.0.0",
				},
			},
			expected: ComponentTypeKustomize,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.config.GetType()
			if result != tt.expected {
				t.Errorf("GetType() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestComponentRegistry_Validate_MutuallyExclusiveHelmKustomize(t *testing.T) {
	t.Run("helm only is valid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "test-helm",
					DisplayName: "Test Helm",
					Helm: HelmConfig{
						DefaultRepository: "https://charts.example.com",
						DefaultChart:      "example/chart",
					},
				},
			},
		}
		errs := registry.Validate()
		for _, e := range errs {
			if strings.Contains(e.Error(), "both helm and kustomize") {
				t.Errorf("unexpected error for helm-only component: %v", e)
			}
		}
	})

	t.Run("kustomize only is valid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "test-kustomize",
					DisplayName: "Test Kustomize",
					Kustomize: KustomizeConfig{
						DefaultSource: "https://github.com/example/repo",
					},
				},
			},
		}
		errs := registry.Validate()
		for _, e := range errs {
			if strings.Contains(e.Error(), "both helm and kustomize") {
				t.Errorf("unexpected error for kustomize-only component: %v", e)
			}
		}
	})

	t.Run("both helm and kustomize is invalid", func(t *testing.T) {
		registry := &ComponentRegistry{
			Components: []ComponentConfig{
				{
					Name:        "test-both",
					DisplayName: "Test Both",
					Helm: HelmConfig{
						DefaultRepository: "https://charts.example.com",
						DefaultChart:      "example/chart",
					},
					Kustomize: KustomizeConfig{
						DefaultSource: "https://github.com/example/repo",
					},
				},
			},
		}
		errs := registry.Validate()
		found := false
		for _, e := range errs {
			if strings.Contains(e.Error(), "both helm and kustomize") {
				found = true
				break
			}
		}
		if !found {
			t.Error("expected error about both helm and kustomize configuration")
		}
	})
}

func TestHelmConfig_DefaultNamespace(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	tests := []struct {
		name              string
		expectedNamespace string
	}{
		{"gpu-operator", "gpu-operator"},
		{"network-operator", "nvidia-network-operator"},
		{"cert-manager", "cert-manager"},
		{"nvsentinel", "nvsentinel"},
		{"nodewright-operator", "nodewright"},
		{"kube-prometheus-stack", "monitoring"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comp := registry.Get(tt.name)
			if comp == nil {
				t.Fatalf("component %s not found in registry", tt.name)
			}
			if comp.Helm.DefaultNamespace != tt.expectedNamespace {
				t.Errorf("DefaultNamespace = %q, want %q", comp.Helm.DefaultNamespace, tt.expectedNamespace)
			}
		})
	}
}

func TestHelmConfig_DefaultNamespaceParsing(t *testing.T) {
	yamlData := `
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: test-component
    displayName: Test Component
    valueOverrideKeys:
      - testcomp
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/test-component
      defaultNamespace: custom-namespace
`

	var registry ComponentRegistry
	err := yaml.Unmarshal([]byte(yamlData), &registry)
	if err != nil {
		t.Fatalf("failed to unmarshal YAML: %v", err)
	}

	if len(registry.Components) != 1 {
		t.Fatalf("expected 1 component, got %d", len(registry.Components))
	}

	comp := registry.Components[0]
	if comp.Helm.DefaultNamespace != "custom-namespace" {
		t.Errorf("Helm.DefaultNamespace = %q, want %q", comp.Helm.DefaultNamespace, "custom-namespace")
	}
}

func TestKustomizeConfig_Parsing(t *testing.T) {
	// Test that KustomizeConfig can be parsed correctly from YAML
	const (
		testKustomizeSource = "https://github.com/example/my-app"
		testKustomizePath   = "deploy/production"
		testKustomizeTag    = "v1.0.0"
	)

	yamlData := `
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: my-kustomize-app
    displayName: My Kustomize App
    valueOverrideKeys:
      - mykustomize
    kustomize:
      defaultSource: https://github.com/example/my-app
      defaultPath: deploy/production
      defaultTag: v1.0.0
`

	var registry ComponentRegistry
	err := yaml.Unmarshal([]byte(yamlData), &registry)
	if err != nil {
		t.Fatalf("failed to unmarshal YAML: %v", err)
	}

	if len(registry.Components) != 1 {
		t.Fatalf("expected 1 component, got %d", len(registry.Components))
	}

	comp := registry.Components[0]
	if comp.Name != "my-kustomize-app" {
		t.Errorf("Name = %q, want %q", comp.Name, "my-kustomize-app")
	}
	if comp.Kustomize.DefaultSource != testKustomizeSource {
		t.Errorf("Kustomize.DefaultSource = %q, want %q", comp.Kustomize.DefaultSource, testKustomizeSource)
	}
	if comp.Kustomize.DefaultPath != testKustomizePath {
		t.Errorf("Kustomize.DefaultPath = %q, want %q", comp.Kustomize.DefaultPath, testKustomizePath)
	}
	if comp.Kustomize.DefaultTag != testKustomizeTag {
		t.Errorf("Kustomize.DefaultTag = %q, want %q", comp.Kustomize.DefaultTag, testKustomizeTag)
	}

	// Verify GetType returns Kustomize
	if comp.GetType() != ComponentTypeKustomize {
		t.Errorf("GetType() = %v, want %v", comp.GetType(), ComponentTypeKustomize)
	}
}

// buildProviderWithRegistry returns an in-memory provider whose registry.yaml
// declares a single component whose name is derived from the supplied tag
// (e.g., "registry-alpha.yaml" -> component name "alpha-only"). This lets
// isolation tests verify that the component registry cache keyed by
// DataProvider populates distinct entries.
func buildProviderWithRegistry(t *testing.T, tag string) DataProvider {
	t.Helper()
	// Derive a component name from the tag for unambiguous assertions.
	var compName string
	switch {
	case strings.Contains(tag, "alpha"):
		compName = "alpha-only"
	case strings.Contains(tag, "beta"):
		compName = "beta-only"
	default:
		compName = "evict-only"
	}

	registryYAML := []byte("apiVersion: aicr.run/v1beta1\n" +
		"kind: ComponentRegistry\n" +
		"components:\n" +
		"  - name: " + compName + "\n" +
		"    displayName: " + compName + "\n")

	files := map[string][]byte{
		"registry.yaml": registryYAML,
	}
	return newInMemoryProvider(tag, files)
}

func TestGetComponentRegistry_PerProviderIsolation(t *testing.T) {
	dpA := buildProviderWithRegistry(t, "registry-alpha.yaml")
	dpB := buildProviderWithRegistry(t, "registry-beta.yaml")

	rA, err := GetComponentRegistryFor(dpA)
	if err != nil {
		t.Fatalf("registry A: %v", err)
	}
	rB, err := GetComponentRegistryFor(dpB)
	if err != nil {
		t.Fatalf("registry B: %v", err)
	}

	if rA == rB {
		t.Fatal("expected distinct registries for distinct providers")
	}
	if rA.Get("alpha-only") == nil {
		t.Errorf("registry A missing alpha-only component")
	}
	if rA.Get("beta-only") != nil {
		t.Errorf("registry A leaked beta-only component")
	}
	if rB.Get("beta-only") == nil {
		t.Errorf("registry B missing beta-only component")
	}
	if rB.Get("alpha-only") != nil {
		t.Errorf("registry B leaked alpha-only component")
	}
}

func TestLoadComponentRegistry_ReleaseNHeaders(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		kind       string
		wantErr    bool
	}{
		{name: "current alpha", apiVersion: ComponentRegistryAPIVersion, kind: ComponentRegistryKind},
		{name: "target beta", apiVersion: "aicr.run/v1beta1", kind: ComponentRegistryKind},
		{name: "empty version", apiVersion: "", kind: ComponentRegistryKind, wantErr: true},
		{name: "unknown version", apiVersion: "aicr.run/v9", kind: ComponentRegistryKind, wantErr: true},
		{name: "wrong kind", apiVersion: ComponentRegistryAPIVersion, kind: "RecipeMetadata", wantErr: true},
		{name: "second document", apiVersion: ComponentRegistryAPIVersion, kind: ComponentRegistryKind + "\n---", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp := newInMemoryProvider("registry-header-"+tt.name, map[string][]byte{
				"registry.yaml": fmt.Appendf(nil, "apiVersion: %s\nkind: %s\ncomponents: []\n", tt.apiVersion, tt.kind),
			})
			t.Cleanup(func() { EvictCachedRegistry(dp) })

			_, err := GetComponentRegistryFor(dp)
			if tt.wantErr {
				if err == nil {
					t.Fatal("GetComponentRegistryFor() error = nil, want header rejection")
				}
				if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
					t.Fatalf("error = %v, want ErrCodeInvalidRequest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetComponentRegistryFor() error = %v", err)
			}
		})
	}
}

func TestEvictCachedRegistry_Refetches(t *testing.T) {
	dp := buildProviderWithRegistry(t, "registry-evict.yaml")
	first, err := GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	EvictCachedRegistry(dp)
	second, err := GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first == second {
		t.Errorf("expected fresh registry after evict")
	}
}

func TestEvictCachedRegistry_NilIsNoOp(t *testing.T) {
	dp := buildProviderWithRegistry(t, "registry-evict.yaml")
	first, err := GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// Evicting nil must not disturb other providers' cached entries.
	EvictCachedRegistry(nil)
	second, err := GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first != second {
		t.Errorf("expected same cached registry after nil evict, got fresh")
	}
}

func TestGetComponentRegistryFor_NilProviderFallsBack(t *testing.T) {
	// A nil provider falls back to defaultEmbeddedProvider; the call should
	// succeed and return the embedded registry without panicking.
	r, err := GetComponentRegistryFor(nil)
	if err != nil {
		t.Fatalf("nil provider: %v", err)
	}
	if r == nil {
		t.Fatal("expected non-nil registry for nil provider fallback")
	}
}

// TestRegistryReservesDeployerKey guards the --set deployer: reserved
// prefix (#1625): a component named "deployer" or using "deployer" as a
// valueOverrideKey would make `--set deployer:...` ambiguous between
// component Helm values and deployer-level Argo options.
func TestRegistryReservesDeployerKey(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}

	for _, comp := range registry.Components {
		if comp.Name == "deployer" {
			t.Errorf("component name %q collides with the reserved --set deployer: prefix", comp.Name)
		}
		for _, key := range comp.ValueOverrideKeys {
			if key == "deployer" {
				t.Errorf("component %q uses reserved override key %q", comp.Name, key)
			}
		}
	}
}

// TestLoadRegistry_RejectsReservedDeployerKey verifies the registry
// loader fails closed for EVERY loaded registry — including external
// --data registries that bypass the embedded-registry guard test above —
// when a component claims the reserved "deployer" name or override key.
// See #1625.
func TestLoadRegistry_RejectsReservedDeployerKey(t *testing.T) {
	tests := []struct {
		name         string
		registryYAML string
		errSubstr    string
	}{
		{
			name: "component named deployer rejected",
			registryYAML: "apiVersion: aicr.run/v1beta1\n" +
				"kind: ComponentRegistry\n" +
				"components:\n" +
				"  - name: deployer\n" +
				"    displayName: Deployer\n",
			errSubstr: "reserved",
		},
		{
			name: "component aliasing deployer via valueOverrideKeys rejected",
			registryYAML: "apiVersion: aicr.run/v1beta1\n" +
				"kind: ComponentRegistry\n" +
				"components:\n" +
				"  - name: my-operator\n" +
				"    displayName: My Operator\n" +
				"    valueOverrideKeys: [deployer]\n",
			errSubstr: `"my-operator"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp := newInMemoryProvider("reserved-"+tt.name, map[string][]byte{
				"registry.yaml": []byte(tt.registryYAML),
			})
			_, err := GetComponentRegistryFor(dp)
			if err == nil {
				t.Fatal("expected registry load to fail on reserved deployer key, got nil error")
			}
			if !strings.Contains(err.Error(), tt.errSubstr) {
				t.Errorf("error %q does not mention %q", err.Error(), tt.errSubstr)
			}
			if !strings.Contains(err.Error(), ReservedDeployerKey) {
				t.Errorf("error %q does not name the reserved key %q", err.Error(), ReservedDeployerKey)
			}
		})
	}
}

// TestLoadRegistry_RejectsKustomizeManifestFiles verifies the registry
// loader fails closed when a Kustomize-typed component declares
// registry-level manifestFiles defaults. validateComponentRef rejects
// Kustomize refs carrying manifestFiles, so a registry entry combining
// both would be clone-filled into every referencing recipe and fail
// resolution in every consumer at once — surface the config mistake at
// load time instead (same fail-closed contract as the reserved
// deployer-key guard above).
func TestLoadRegistry_RejectsKustomizeManifestFiles(t *testing.T) {
	registryYAML := "apiVersion: aicr.run/v1beta1\n" +
		"kind: ComponentRegistry\n" +
		"components:\n" +
		"  - name: my-kustomize-app\n" +
		"    displayName: My Kustomize App\n" +
		"    kustomize:\n" +
		"      defaultSource: https://github.com/example/my-app\n" +
		"      defaultPath: deploy/production\n" +
		"      defaultTag: v1.0.0\n" +
		"    manifestFiles:\n" +
		"      - components/my-kustomize-app/manifests/extra.yaml\n"
	dp := newInMemoryProvider("kustomize-manifestfiles", map[string][]byte{
		"registry.yaml": []byte(registryYAML),
	})
	_, err := GetComponentRegistryFor(dp)
	if err == nil {
		t.Fatal("expected registry load to fail on Kustomize component with manifestFiles, got nil error")
	}
	if !strings.Contains(err.Error(), `"my-kustomize-app"`) {
		t.Errorf("error %q does not name the offending component", err.Error())
	}
	if !strings.Contains(err.Error(), "manifestFiles") {
		t.Errorf("error %q does not mention manifestFiles", err.Error())
	}
	// Fail-closed contract: the guard must surface a 4xx invalid-request
	// (a registry misconfiguration is a bad input, not an internal fault),
	// mirroring the coherence-check precedent in
	// componentref_coherence_test.go. Asserting only the message would stay
	// green if the guard's code silently regressed to ErrCodeInternal.
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("want ErrCodeInvalidRequest, got %v", err)
	}
}

func TestComponentRegistry_ManifestFilesResolve(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := GetComponentRegistryFor(provider)
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}
	for _, comp := range registry.Components {
		for _, mf := range comp.ManifestFiles {
			data, err := provider.ReadFile(context.Background(), mf)
			if err != nil {
				t.Errorf("component %q manifestFiles entry %q is not readable from embedded data: %v",
					comp.Name, mf, err)
				continue
			}
			if len(bytes.TrimSpace(data)) == 0 {
				t.Errorf("component %q manifestFiles entry %q is empty", comp.Name, mf)
			}
		}
	}

	// Regression sentinel pinned to kueue: a generic "some component has
	// manifestFiles" check stays green if kueue's quota entries are
	// dropped while another component still declares a list. Assert the
	// kueue component and its exact quota CR paths.
	kueue := registry.Get("kueue")
	if kueue == nil {
		t.Fatal("registry has no kueue component")
	}
	wantManifests := []string{
		"components/kueue/manifests/resource-flavor.yaml",
		"components/kueue/manifests/cluster-queue.yaml",
		"components/kueue/manifests/local-queue.yaml",
	}
	if !slices.Equal(kueue.ManifestFiles, wantManifests) {
		t.Errorf("kueue manifestFiles = %v, want %v (dependency-ordered quota CRs)",
			kueue.ManifestFiles, wantManifests)
	}
}

func TestComponentConfigUpgradesFile(t *testing.T) {
	registryYAML := []byte("apiVersion: " + ComponentRegistryAPIVersion + "\n" +
		"kind: " + ComponentRegistryKind + "\n" +
		"components:\n" +
		"  - name: nodewright-operator\n" +
		"    displayName: NodeWright Operator\n" +
		"    upgrades:\n" +
		"      file: components/nodewright-operator/upgrades.yaml\n")

	var registry ComponentRegistry
	if err := yaml.Unmarshal(registryYAML, &registry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(registry.Components) != 1 {
		t.Fatalf("components = %d, want 1", len(registry.Components))
	}
	if got := registry.Components[0].Upgrades.File; got != "components/nodewright-operator/upgrades.yaml" {
		t.Errorf("Upgrades.File = %q, want %q", got, "components/nodewright-operator/upgrades.yaml")
	}
}

func TestComponentConfigUpgradesAbsent(t *testing.T) {
	registryYAML := []byte("apiVersion: " + ComponentRegistryAPIVersion + "\n" +
		"kind: " + ComponentRegistryKind + "\n" +
		"components:\n" +
		"  - name: nfd\n" +
		"    displayName: Node Feature Discovery\n")

	var registry ComponentRegistry
	if err := yaml.Unmarshal(registryYAML, &registry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := registry.Components[0].Upgrades.File; got != "" {
		t.Errorf("Upgrades.File = %q, want empty for a component with no upgrades key", got)
	}
}

func TestValidateMixinSafeOverridePaths(t *testing.T) {
	tests := []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{name: "empty allowlist is valid"},
		{name: "well-formed unique leaf paths", paths: []string{"global.tracing.enabled", "global.auditLogging.enabled"}},
		{name: "empty string entry", paths: []string{""}, wantErr: "not a well-formed dotted path"},
		{name: "leading dot", paths: []string{".global.tracing.enabled"}, wantErr: "not a well-formed dotted path"},
		{name: "trailing dot", paths: []string{"global.tracing.enabled."}, wantErr: "not a well-formed dotted path"},
		{name: "double dot", paths: []string{"global..enabled"}, wantErr: "not a well-formed dotted path"},
		{name: "literal duplicate", paths: []string{"global.tracing.enabled", "global.tracing.enabled"}, wantErr: "more than once"},
		{name: "ancestor/descendant pair", paths: []string{"global.tracing", "global.tracing.enabled"}, wantErr: "one an ancestor of the other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comp := &ComponentConfig{Name: "test-component", MixinSafeOverridePaths: tt.paths}
			err := validateMixinSafeOverridePaths(comp)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestComponentRegistryValidate_MixinSafeOverridePaths pins the allowlist
// rules to the EXPORTED contract, not just the loader path: a registry
// constructed directly (SDK callers, an external --data catalog assembled in
// Go) never goes through loadComponentRegistryFor, so Validate() is the only
// gate it sees. The sibling test above calls the private helper and would
// stay green even if Validate() dropped the check entirely.
func TestComponentRegistryValidate_MixinSafeOverridePaths(t *testing.T) {
	tests := []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{name: "well-formed allowlist passes", paths: []string{"global.tracing.enabled"}},
		{name: "malformed path is rejected", paths: []string{"global..enabled"}, wantErr: "not a well-formed dotted path"},
		{name: "duplicate entry is rejected", paths: []string{"global.tracing.enabled", "global.tracing.enabled"}, wantErr: "more than once"},
		{name: "ancestor/descendant pair is rejected", paths: []string{"global.tracing", "global.tracing.enabled"}, wantErr: "one an ancestor of the other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := &ComponentRegistry{
				Components: []ComponentConfig{{
					Name:                   "test-component",
					DisplayName:            "Test Component",
					MixinSafeOverridePaths: tt.paths,
				}},
			}
			errs := registry.Validate()
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("Validate() = %v, want no errors", errs)
				}
				return
			}
			found := false
			for _, err := range errs {
				if strings.Contains(err.Error(), tt.wantErr) {
					found = true
				}
			}
			if !found {
				t.Errorf("Validate() = %v, want an error containing %q", errs, tt.wantErr)
			}
		})
	}
}

func TestComponentRegistryValidate_OwnsCRDsExcludeSubcharts(t *testing.T) {
	tests := []struct {
		name     string
		ownsCRDs bool
		exclude  []string
		wantErrs []string
	}{
		{name: "owner with bare subchart names passes", ownsCRDs: true, exclude: []string{"mongodb-store", "sub_chart.v2"}},
		{name: "owner without exclusions passes", ownsCRDs: true},
		{name: "exclusions without ownsCRDs are rejected", exclude: []string{"mongodb-store"}, wantErrs: []string{"set without ownsCRDs"}},
		{name: "empty name is rejected", ownsCRDs: true, exclude: []string{""}, wantErrs: []string{`entry "" must be a bare subchart name`}},
		{name: "path separator is rejected", ownsCRDs: true, exclude: []string{"charts/mongodb-store"}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "glob star is rejected", ownsCRDs: true, exclude: []string{"mongodb-*"}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "glob question mark is rejected", ownsCRDs: true, exclude: []string{"mongodb?store"}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "glob bracket is rejected", ownsCRDs: true, exclude: []string{"mongodb[a]"}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "space is rejected", ownsCRDs: true, exclude: []string{"mongodb store"}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "dot is rejected", ownsCRDs: true, exclude: []string{"."}, wantErrs: []string{"must be a bare subchart name"}},
		{name: "dot-dot is rejected", ownsCRDs: true, exclude: []string{".."}, wantErrs: []string{"must be a bare subchart name"}},
		{
			name:     "both rules report independently",
			exclude:  []string{"a/b"},
			wantErrs: []string{"set without ownsCRDs", "must be a bare subchart name"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := &ComponentRegistry{
				Components: []ComponentConfig{{
					Name:                     "test-component",
					DisplayName:              "Test Component",
					OwnsCRDs:                 tt.ownsCRDs,
					OwnsCRDsExcludeSubcharts: tt.exclude,
				}},
			}
			errs := registry.Validate()
			if len(errs) != len(tt.wantErrs) {
				t.Fatalf("Validate() = %v, want %d error(s) containing %q", errs, len(tt.wantErrs), tt.wantErrs)
			}
			for i, want := range tt.wantErrs {
				if !strings.Contains(errs[i].Error(), want) {
					t.Errorf("Validate()[%d] = %v, want it to contain %q", i, errs[i], want)
				}
				if errorstest.ReportedCode(errs[i]) != errors.ErrCodeInvalidRequest {
					t.Errorf("Validate()[%d] code = %v, want ErrCodeInvalidRequest", i, errs[i])
				}
			}
		})
	}
}

// TestComponentRegistry_KubeflowTrainerDiffAPIVersions pins the shipped entry
// that fixes #4346: without it, helm-diff renders kubeflow-trainer with no
// cluster API versions and the JobSet subchart's ServiceMonitor template fails
// every helmfile diff and apply, which only a live cluster would show.
func TestComponentRegistry_KubeflowTrainerDiffAPIVersions(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("failed to load component registry: %v", err)
	}
	component := registry.Get("kubeflow-trainer")
	if component == nil {
		t.Fatal("kubeflow-trainer not found in registry")
	}
	if !slices.Contains(component.DiffAPIVersions, "monitoring.coreos.com/v1/ServiceMonitor") {
		t.Errorf("kubeflow-trainer diffAPIVersions = %v, want it to contain monitoring.coreos.com/v1/ServiceMonitor", component.DiffAPIVersions)
	}
}

func TestComponentRegistryValidate_DiffAPIVersions(t *testing.T) {
	const sm = "monitoring.coreos.com/v1/ServiceMonitor"
	tests := []struct {
		name         string
		selfRef      bool
		postManifest bool
		apiVersions  []string
		wantErrs     []string
	}{
		{name: "with hasSelfRefCRDs passes", selfRef: true, apiVersions: []string{sm, "v1/ConfigMap"}},
		{name: "with manifestsUseChartCRDs passes", postManifest: true, apiVersions: []string{sm}},
		{name: "unset passes without either flag"},
		{name: "without a disableValidation flag is rejected", apiVersions: []string{sm},
			wantErrs: []string{"set without hasSelfRefCRDs or manifestsUseChartCRDs"}},
		{name: "empty entry is rejected", selfRef: true, apiVersions: []string{""}, wantErrs: []string{`entry ""`}},
		{name: "entry without a slash is rejected", selfRef: true, apiVersions: []string{"ServiceMonitor"},
			wantErrs: []string{`entry "ServiceMonitor"`}},
		{name: "entry with a space is rejected", selfRef: true, apiVersions: []string{"monitoring.coreos.com/v1/ Service"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "entry with a newline is rejected", selfRef: true, apiVersions: []string{sm + "\n"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "empty segment is rejected", selfRef: true, apiVersions: []string{"monitoring.coreos.com//ServiceMonitor"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "too many segments are rejected", selfRef: true, apiVersions: []string{"a/b/c/d"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "duplicate entry is rejected", selfRef: true, apiVersions: []string{sm, sm},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "group/version entry passes", selfRef: true, apiVersions: []string{"monitoring.coreos.com/v1"}},
		{name: "option-shaped entry is rejected", selfRef: true, apiVersions: []string{"--kube-context=a/b"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "segment with = is rejected", selfRef: true, apiVersions: []string{"monitoring.coreos.com/v1=x/ServiceMonitor"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
		{name: "segment with a leading dash is rejected", selfRef: true, apiVersions: []string{"-x/v1/ServiceMonitor"},
			wantErrs: []string{"must be a unique group/version/Kind"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := &ComponentRegistry{
				Components: []ComponentConfig{{
					Name:                  "test-component",
					DisplayName:           "Test Component",
					HasSelfRefCRDs:        tt.selfRef,
					ManifestsUseChartCRDs: tt.postManifest,
					DiffAPIVersions:       tt.apiVersions,
				}},
			}
			errs := registry.Validate()
			if len(errs) != len(tt.wantErrs) {
				t.Fatalf("Validate() = %v, want %d error(s) containing %q", errs, len(tt.wantErrs), tt.wantErrs)
			}
			for i, want := range tt.wantErrs {
				if !strings.Contains(errs[i].Error(), want) {
					t.Errorf("Validate()[%d] = %v, want it to contain %q", i, errs[i], want)
				}
				if errorstest.ReportedCode(errs[i]) != errors.ErrCodeInvalidRequest {
					t.Errorf("Validate()[%d] code = %v, want ErrCodeInvalidRequest", i, errs[i])
				}
			}
		})
	}
}

// TestLoadComponentRegistry_DiffAPIVersions pins that a loaded registry,
// external --data registries included, rejects a malformed diffAPIVersions
// entry at load rather than passing it to helm-diff.
func TestLoadComponentRegistry_DiffAPIVersions(t *testing.T) {
	tests := []struct {
		name    string
		entry   string
		selfRef bool
		wantErr string
	}{
		{name: "valid", entry: "monitoring.coreos.com/v1/ServiceMonitor", selfRef: true},
		{name: "empty-segment", entry: "monitoring.coreos.com//ServiceMonitor", selfRef: true, wantErr: "must be a unique group/version/Kind"},
		{name: "no-bypass", entry: "monitoring.coreos.com/v1/ServiceMonitor", wantErr: "set without hasSelfRefCRDs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := fmt.Sprintf("apiVersion: aicr.run/v1beta1\nkind: %s\ncomponents:\n- name: example\n  hasSelfRefCRDs: %t\n  diffAPIVersions: [%q]\n",
				ComponentRegistryKind, tt.selfRef, tt.entry)
			dp := newInMemoryProvider("registry-diff-api-versions-"+tt.name, map[string][]byte{"registry.yaml": []byte(registry)})
			t.Cleanup(func() { EvictCachedRegistry(dp) })

			_, err := GetComponentRegistryFor(dp)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("GetComponentRegistryFor() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("GetComponentRegistryFor() error = nil, want rejection containing %q", tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestManifestValuesChartVersions(t *testing.T) {
	// Recheck the chart templates and their dependencies before updating
	// a pin here. A new chart may start using a formerly ignored value.
	const nvidia = "https://helm.ngc.nvidia.com/nvidia"
	checked := map[string]struct{ source, chart, version string }{
		"agentgateway":       {"oci://cr.agentgateway.dev/charts", "agentgateway", "v1.8.1"},
		"grove":              {"oci://ghcr.io/ai-dynamo/grove", "grove-charts", "v0.1.0-alpha.17"},
		"prometheus-adapter": {"https://prometheus-community.github.io/helm-charts", "prometheus-adapter", "5.5.0"},
		"gpu-operator":       {nvidia, "gpu-operator", "v26.7.3"},
		"kubeflow-trainer":   {"oci://ghcr.io/kubeflow/charts", "kubeflow-trainer", "2.4.0"},
		"network-operator":   {nvidia, "network-operator", "26.7.1"},
		"nktp":               {nvidia, "nktp", "0.5.0"},
		"slinky-slurm":       {"oci://ghcr.io/slinkyproject/charts", "slurm", "1.2.6"},
	}
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range checked {
		comp := registry.Get(name)
		ref := ComponentRef{Name: name}
		ref.ApplyRegistryDefaults(comp)
		rules := comp.ManifestValuesFor(ref)
		if ref.Source != want.source || ref.EffectiveChart() != want.chart || ref.Version != want.version ||
			len(rules.ManifestOnly)+len(rules.ChartReads) == 0 {

			t.Errorf("recheck manifestValues for %s against %s/%s %s", name, ref.Source, ref.EffectiveChart(), ref.Version)
		}
	}
	gateway := registry.Get("agentgateway")
	ref := ComponentRef{Name: "agentgateway", Version: "1.8.1"}
	ref.ApplyRegistryDefaults(gateway)
	if gateway.ManifestValuesFor(ref).ManifestOnly != nil {
		t.Error("OCI tags 1.8.1 and v1.8.1 must not share rules")
	}
	ref.Version, ref.Chart = "v1.8.1", "replacement"
	if gateway.ManifestValuesFor(ref).ManifestOnly != nil {
		t.Error("a replacement chart must not inherit the original chart's rules")
	}
}

func TestManifestValuesCoverShippedVersions(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	store, err := loadMetadataStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check := func(source string, ref ComponentRef) {
		comp := registry.Get(ref.Name)
		if comp == nil || len(comp.ManifestValues) == 0 {
			return
		}
		ref.ApplyRegistryDefaults(comp)
		// Nebius ships a different chart with a static NIC policy. Its tag
		// must not be recorded as a version of NVIDIA's chart.
		const nebius = "oci://cr.eu-north1.nebius.cloud/marketplace/nebius/nvidia-network-operator/chart"
		const policy = "components/network-operator/manifests/nic-cluster-policy-nebius-b300.yaml"
		if ref.Name == "network-operator" && ref.Source == nebius &&
			ref.EffectiveChart() == "network-operator" && ref.Version == "25.7.0" &&
			len(ref.PreManifestFiles) == 0 && slices.Equal(ref.ManifestFiles, []string{policy}) {

			data, err := GetEmbeddedFS().ReadFile(policy)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte("{{")) {
				t.Errorf("%s now uses a template. Recheck manifestValues for the Nebius chart", policy)
			}
			return
		}
		rules := comp.ManifestValuesFor(ref)
		if len(rules.ManifestOnly)+len(rules.ChartReads) == 0 {
			t.Errorf("%s pins %s to %s/%s %s without a matching manifestValues entry. "+
				"Recheck the chart templates and dependencies and update recipes/registry.yaml",
				source, ref.Name, ref.Source, ref.EffectiveChart(), ref.Version)
		}
	}
	for _, name := range registry.Names() {
		check("registry", ComponentRef{Name: name})
	}
	// An overlay can keep an older chart after the registry moves on.
	checkRefs := func(source string, refs []ComponentRef) {
		for _, ref := range refs {
			if ref.Version != "" || ref.Source != "" || ref.Chart != "" {
				check(source, ref)
			}
		}
	}
	if store.Base != nil {
		checkRefs(baseSource(), store.Base.Spec.ComponentRefs)
	}
	for name, overlay := range store.Overlays {
		checkRefs(overlaySource(name), overlay.Spec.ComponentRefs)
	}
	for name, mixin := range store.Mixins {
		checkRefs(mixinSource(name), mixin.Spec.ComponentRefs)
	}
}

func TestManifestValuesRequireExactVersion(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	comp := *registry.Get("gpu-operator")
	comp.ManifestValues = map[string]ManifestValueRules{"26.x": {ChartReads: []string{"driver.enabled"}}}
	errorstest.WantError(t, validateManifestValues(&comp), errors.ErrCodeInvalidRequest, "exact chart version")
}

func TestLoadComponentRegistry_ManifestValues(t *testing.T) {
	const pin = "helm: {defaultRepository: https://charts.example.com, defaultChart: example, defaultVersion: 1.0.0}"
	for _, tt := range []struct {
		name, helm, declaration, wantErr string
	}{
		{"valid", pin, "manifestOnly: {pre.yaml: [agent.create, agent.env.*]}", ""},
		{"shared only", pin, "chartReads: [agent.name]", ""},
		{"invalid chart read", pin, "chartReads: [agent.*]", "invalid chart path"},
		{"invalid template input", pin, "chartReads: [agent.name]\n      templateInputs: [agent..extra]", "invalid chart path"},
		{"missing file", pin, "{}", "at least one file"},
		{"interior wildcard", pin, "manifestOnly: {pre.yaml: [agent.*.create]}", "invalid value path"},
		{"chart not pinned", "", "manifestOnly: {pre.yaml: [agent.create]}", "without a pinned Helm chart"},
		{"invalid file", pin, "manifestOnly: {../pre.yaml: [agent.create]}", "relative manifest file"},
		{"no values", pin, "manifestOnly: {pre.yaml: []}", "at least one value path"},
		{"malformed path", pin, "manifestOnly: {pre.yaml: [agent..create]}", "invalid value path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			registry := fmt.Sprintf("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n"+
				"- name: example\n  %s\n  manifestValues:\n    \"1.0.0\":\n      %s\n", tt.helm, tt.declaration)
			dp := newInMemoryProvider(tt.name, map[string][]byte{RegistryFileName: []byte(registry)})
			t.Cleanup(func() { EvictCachedRegistry(dp) })
			_, err := GetComponentRegistryFor(dp)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLoadComponentRegistry_HelmDefaultDigest pins the load-time contract for
// helm.defaultDigest: the SHA-256 of the pinned chart archive, written
// sha256:<64 lowercase hex>, and only on an entry that pins both a chart and
// a version. A malformed digest on any loaded registry, external --data
// registries included, fails the load rather than reaching bundle time.
func TestLoadComponentRegistry_HelmDefaultDigest(t *testing.T) {
	const validDigest = "sha256:0d3b0d3f8f5c2b7a9e1c4d6f8a0b2c4e6f8a0b2c4d6e8f0a1b3c5d7e9f1a3b5c"
	tests := []struct {
		name         string
		helm         string
		noRepository bool
		wantErr      string
	}{
		{name: "absent", helm: "defaultChart: example/chart\n    defaultVersion: 1.0.0"},
		{name: "valid", helm: "defaultChart: example/chart\n    defaultVersion: 1.0.0\n    defaultDigest: " + validDigest},
		{name: "wrong algorithm", helm: "defaultChart: example/chart\n    defaultVersion: 1.0.0\n    defaultDigest: sha512:" + strings.Repeat(validDigest[len("sha256:"):], 2),
			wantErr: "sha256:<64 lowercase hex>"},
		{name: "no pinned version", helm: "defaultChart: example/chart\n    defaultDigest: " + validDigest,
			wantErr: "pins no chart version"},
		{name: "no chart", helm: "defaultVersion: 1.0.0\n    defaultDigest: " + validDigest,
			wantErr: "pins no chart"},
		{name: "no repository", helm: "defaultChart: example/chart\n    defaultVersion: 1.0.0\n    defaultDigest: " + validDigest,
			noRepository: true, wantErr: "pins no chart repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repository := "defaultRepository: https://charts.example.com\n    "
			if tt.noRepository {
				repository = ""
			}
			registry := fmt.Sprintf("apiVersion: aicr.run/v1beta1\nkind: %s\ncomponents:\n- name: example\n  helm:\n    %s%s\n",
				ComponentRegistryKind, repository, tt.helm)
			dp := newInMemoryProvider("registry-digest-"+tt.name, map[string][]byte{"registry.yaml": []byte(registry)})
			t.Cleanup(func() { EvictCachedRegistry(dp) })

			reg, err := GetComponentRegistryFor(dp)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("GetComponentRegistryFor() error = nil, want rejection containing %q", tt.wantErr)
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), `"example"`) {
					t.Errorf("error = %v, want it to name the component and contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetComponentRegistryFor() error = %v", err)
			}
			if tt.name == "valid" && reg.Get("example").Helm.DefaultDigest != validDigest {
				t.Errorf("DefaultDigest = %q, want %q", reg.Get("example").Helm.DefaultDigest, validDigest)
			}
		})
	}
}

const testArchiveDigest = "sha256:0d3b0d3f8f5c2b7a9e1c4d6f8a0b2c4e6f8a0b2c4d6e8f0a1b3c5d7e9f1a3b5c"

// TestDecodeRecipeResult_AcceptsArchiveDigest covers the reader half of
// ADR-022 §3 for componentRefs[].archiveDigest: a profile RecipeResult is
// decoded strictly, so a reader without the field rejects every recipe that
// carries it.
func TestDecodeRecipeResult_AcceptsArchiveDigest(t *testing.T) {
	refs := "componentRefs:\n  - name: gpu-operator\n    type: Helm\n    source: https://charts.example.com\n" +
		"    chart: gpu-operator\n    version: v1.0.0\n    archiveDigest: " + testArchiveDigest + "\n"
	tests := []struct {
		name     string
		document string
	}{
		{"profile, decoded strictly", "apiVersion: " + RecipeProfileAPIVersion + "\nkind: RecipeResult\n" +
			"metadata:\n  selectedProfile:\n    name: gpuStack\n    value: driver-installed\n    ownedPaths: {}\n" + refs},
		{"stable, decoded leniently", "apiVersion: " + RecipeResultAPIVersion + "\nkind: RecipeResult\n" + refs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fromYAML, err := DecodeRecipeResult([]byte(tt.document), serializer.FormatYAML)
			if err != nil {
				t.Fatalf("DecodeRecipeResult(YAML) error = %v", err)
			}
			encoded, err := json.Marshal(fromYAML)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			fromJSON, err := DecodeRecipeResult(encoded, serializer.FormatJSON)
			if err != nil {
				t.Fatalf("DecodeRecipeResult(JSON) error = %v", err)
			}
			for format, result := range map[string]*RecipeResult{"YAML": fromYAML, "JSON": fromJSON} {
				if got := result.ComponentRefs[0].ArchiveDigest; got != testArchiveDigest {
					t.Errorf("%s ArchiveDigest = %q, want %q", format, got, testArchiveDigest)
				}
			}
		})
	}

	t.Run("recipe file loads", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "recipe.yaml")
		recipe := "apiVersion: " + RecipeResultAPIVersion + "\nkind: RecipeResult\n" +
			"componentRefs:\n  - name: custom\n    type: Helm\n    source: https://example.invalid/charts\n" +
			"    chart: custom\n    version: 1.2.3\n    archiveDigest: " + testArchiveDigest + "\n" +
			"deploymentOrder: [custom]\n"
		if err := os.WriteFile(path, []byte(recipe), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := LoadFromFileWithProvider(t.Context(), path, "", "", catalogProvider(t, smallCatalogDir(t, nil), true))
		if err != nil {
			t.Fatalf("LoadFromFileWithProvider() error = %v", err)
		}
		if got := result.ComponentRefs[0].ArchiveDigest; got != testArchiveDigest {
			t.Errorf("ArchiveDigest = %q, want %q", got, testArchiveDigest)
		}
	})
}

// TestAuthoredArchiveDigestRejected covers every path that reads an authored
// overlay or mixin. The digest comes only from the registry, and an authored
// one would reach recipes a release before readers accept it.
func TestAuthoredArchiveDigestRejected(t *testing.T) {
	const wantMessage = `sets archiveDigest on component "custom"`
	digestLine := "      archiveDigest: " + testArchiveDigest + "\n"
	overlay := smallOverlayHeader + "direct\nspec:\n  base: base\n  criteria:\n    service: eks\n" +
		"  componentRefs:\n    - name: custom\n" + digestLine
	mixin := "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: digest\n" +
		"spec:\n  componentRefs:\n    - name: custom\n" + digestLine
	writeFile := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "authored.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	for _, tt := range []struct {
		name, catalogPath, content string
	}{
		{"overlay", "overlays/direct.yaml", overlay},
		{"mixin", "mixins/digest.yaml", mixin},
	} {
		withDigest := func(files map[string][]byte) { files[tt.catalogPath] = []byte(tt.content) }
		t.Run("catalog load/"+tt.name, func(t *testing.T) {
			_, err := LoadMetadataStoreFor(t.Context(), catalogProvider(t, smallCatalogDir(t, withDigest), true))
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, wantMessage)
		})
		t.Run("static catalog validation/"+tt.name, func(t *testing.T) {
			diagnostics, err := ValidateStaticDirectory(t.Context(), smallCatalogDir(t, withDigest))
			if err != nil {
				t.Fatalf("ValidateStaticDirectory() error = %v", err)
			}
			if !slices.ContainsFunc(diagnostics, func(d StaticDiagnostic) bool {
				return strings.Contains(d.Message, wantMessage)
			}) {

				t.Errorf("diagnostics = %+v, want one containing %q", diagnostics, wantMessage)
			}
		})
		t.Run("static file validation/"+tt.name, func(t *testing.T) {
			diagnostics, err := ValidateStatic(t.Context(), writeFile(t, tt.content), smallCatalogDir(t, nil))
			if err != nil {
				t.Fatalf("ValidateStatic() error = %v", err)
			}
			if !slices.ContainsFunc(diagnostics, func(d StaticDiagnostic) bool {
				return d.Field == "spec.componentRefs" && strings.Contains(d.Message, wantMessage)
			}) {

				t.Errorf("diagnostics = %+v, want a spec.componentRefs diagnostic containing %q", diagnostics, wantMessage)
			}
		})
	}

	t.Run("overlay as recipe input", func(t *testing.T) {
		_, err := LoadFromFileWithProvider(t.Context(), writeFile(t, overlay), "", "",
			catalogProvider(t, smallCatalogDir(t, nil), true))
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, wantMessage)
	})

	t.Run("overlay without a digest still loads", func(t *testing.T) {
		if _, err := LoadMetadataStoreFor(t.Context(), catalogProvider(t, smallCatalogDir(t, nil), true)); err != nil {
			t.Fatalf("LoadMetadataStoreFor() error = %v", err)
		}
	})
}

// TestUsesRegistryChart pins the three coordinates a ref keeps to name its
// registry entry's chart archive.
func TestUsesRegistryChart(t *testing.T) {
	cfg := &ComponentConfig{Name: "custom", Helm: HelmConfig{
		DefaultRepository: "https://example.invalid/charts", DefaultChart: "alias/custom", DefaultVersion: "v1.2.3"}}
	pinned := ComponentRef{Name: "custom", Type: ComponentTypeHelm}
	pinned.ApplyRegistryDefaults(cfg)
	with := func(edit func(*ComponentRef)) ComponentRef { ref := pinned; edit(&ref); return ref }

	tests := []struct {
		name string
		ref  ComponentRef
		cfg  *ComponentConfig
		want bool
	}{
		{"registry-resolved ref, repo alias stripped", pinned, cfg, true},
		{"version without its v prefix", with(func(r *ComponentRef) { r.Version = "1.2.3" }), cfg, true},
		{"version override", with(func(r *ComponentRef) { r.Version = "1.2.4" }), cfg, false},
		{"source override", with(func(r *ComponentRef) { r.Source = "https://other.invalid" }), cfg, false},
		{"chart override", with(func(r *ComponentRef) { r.Chart = "other" }), cfg, false},
		{"no registry entry", pinned, nil, false},
		{"entry without a Helm chart", pinned, &ComponentConfig{Name: "custom"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UsesRegistryChart(tt.ref, tt.cfg); got != tt.want {
				t.Errorf("UsesRegistryChart() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPinnedArchiveDigest(t *testing.T) {
	const registryDigest = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	cfg := &ComponentConfig{Name: "custom", Helm: HelmConfig{DefaultRepository: "https://example.invalid/charts",
		DefaultChart: "custom", DefaultVersion: "1.2.3", DefaultDigest: registryDigest}}
	undigested := &ComponentConfig{Name: "custom", Helm: HelmConfig{DefaultRepository: "https://example.invalid/charts",
		DefaultChart: "custom", DefaultVersion: "1.2.3"}}
	pinned := ComponentRef{Name: "custom", Type: ComponentTypeHelm}
	pinned.ApplyRegistryDefaults(cfg)
	with := func(digest, version string) ComponentRef {
		ref := pinned
		ref.ArchiveDigest = digest
		if version != "" {
			ref.Version = version
		}
		return ref
	}

	tests := []struct {
		name    string
		ref     ComponentRef
		cfg     *ComponentConfig
		want    string
		wantErr bool
	}{
		{name: "registry digest for a pinned ref", ref: pinned, cfg: cfg, want: registryDigest},
		{name: "pinned ref repeating the registry digest", ref: with(registryDigest, ""), cfg: cfg, want: registryDigest},
		{name: "pinned ref contradicting the registry digest", ref: with(testArchiveDigest, ""), cfg: cfg, wantErr: true},
		{name: "overridden version keeps its own digest", ref: with(testArchiveDigest, "9.9.9"), cfg: cfg, want: testArchiveDigest},
		{name: "overridden version without a digest", ref: with("", "9.9.9"), cfg: cfg},
		{name: "entry without a digest", ref: with(testArchiveDigest, ""), cfg: undigested, want: testArchiveDigest},
		{name: "component absent from the registry", ref: with(testArchiveDigest, ""), want: testArchiveDigest},
		{name: "nothing pins a digest", ref: pinned, cfg: undigested},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PinnedArchiveDigest(tt.ref, tt.cfg)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeConflict, "one of them is wrong")
				return
			}
			if err != nil {
				t.Fatalf("PinnedArchiveDigest() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("PinnedArchiveDigest() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestLoadRecipe_ArchiveDigestAgainstRegistry covers the file-load boundary
// (PrepareAndValidate): a recipe whose archiveDigest contradicts the registry
// digest for the same chart archive is rejected before anything is bundled.
func TestLoadRecipe_ArchiveDigestAgainstRegistry(t *testing.T) {
	const registryDigest = "sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
	withRegistryDigest := func(files map[string][]byte) {
		files["registry.yaml"] = bytes.Replace(files["registry.yaml"],
			[]byte("      defaultChart: custom\n      defaultVersion: 1.2.3\n"),
			[]byte("      defaultChart: custom\n      defaultVersion: 1.2.3\n      defaultDigest: "+registryDigest+"\n"), 1)
	}
	dp := catalogProvider(t, smallCatalogDir(t, withRegistryDigest), true)
	registry, err := GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatal(err)
	}
	if got := registry.Get("custom").Helm.DefaultDigest; got != registryDigest {
		t.Fatalf("test registry digest = %q, want %q", got, registryDigest)
	}

	tests := []struct {
		name, version, digest, enabled string
		wantErr                        bool
	}{
		{name: "matching digest", version: "1.2.3", digest: registryDigest},
		{name: "contradicting digest", version: "1.2.3", digest: testArchiveDigest, wantErr: true},
		{name: "contradicting digest on a v-prefixed version", version: "v1.2.3", digest: testArchiveDigest, wantErr: true},
		{name: "digest for another version", version: "9.9.9", digest: testArchiveDigest},
		{name: "contradicting digest on a disabled ref", version: "1.2.3", digest: testArchiveDigest, enabled: "false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recipe := "apiVersion: " + RecipeResultAPIVersion + "\nkind: RecipeResult\n" +
				"componentRefs:\n  - name: custom\n    type: Helm\n    source: https://example.invalid/charts\n" +
				"    chart: custom\n    version: " + tt.version + "\n    archiveDigest: " + tt.digest + "\n"
			if tt.enabled != "" {
				recipe += "    overrides:\n      enabled: " + tt.enabled + "\n"
			}
			recipe += "deploymentOrder: [custom]\n"
			path := filepath.Join(t.TempDir(), "recipe.yaml")
			if err := os.WriteFile(path, []byte(recipe), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadFromFileWithProvider(t.Context(), path, "", "", dp)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeConflict, `component "custom" has archiveDigest`)
				return
			}
			if err != nil {
				t.Fatalf("LoadFromFileWithProvider() error = %v", err)
			}
		})
	}
}

func TestComponentRegistry_ValidateArgoCDSyncRetry(t *testing.T) {
	tests := []struct {
		name    string
		retry   *ArgoCDSyncRetryConfig
		wantErr string // empty: valid
	}{
		{name: "unset", retry: nil},
		{name: "valid with condition", retry: &ArgoCDSyncRetryConfig{Limit: 5, WhenComponents: []string{"grove"}}},
		{name: "valid without condition", retry: &ArgoCDSyncRetryConfig{Limit: 1}},
		{name: "zero limit", retry: &ArgoCDSyncRetryConfig{Limit: 0},
			wantErr: `component "dynamo": argocd.syncRetry.limit must be at least 1, got 0`},
		{name: "unknown component", retry: &ArgoCDSyncRetryConfig{Limit: 5, WhenComponents: []string{"grov"}},
			wantErr: `argocd.syncRetry.whenComponents names "grov", which is not another registry component`},
		{name: "self reference", retry: &ArgoCDSyncRetryConfig{Limit: 5, WhenComponents: []string{"dynamo"}},
			wantErr: `argocd.syncRetry.whenComponents names "dynamo", which is not another registry component`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := &ComponentRegistry{Components: []ComponentConfig{
				{Name: "grove", DisplayName: "grove"},
				{Name: "dynamo", DisplayName: "dynamo", ArgoCD: ArgoCDComponentConfig{SyncRetry: tt.retry}},
			}}
			errs := registry.Validate()
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Errorf("Validate() = %v, want no errors", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tt.wantErr) {
				t.Errorf("Validate() = %v, want one error containing %q", errs, tt.wantErr)
			}
		})
	}
}
