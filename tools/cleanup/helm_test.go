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
	stderrors "errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

type helmCall struct {
	timeout time.Duration
	args    string
}

// recordingRun returns run, which answers every call with out and err, and
// calls, which records each call to run.
func recordingRun(out string, err error) (run runFunc, calls *[]helmCall) {
	var recorded []helmCall
	return func(_ context.Context, timeout time.Duration, _ int64, args ...string) ([]byte, error) {
		recorded = append(recorded, helmCall{timeout: timeout, args: strings.Join(args, " ")})
		return []byte(out), err
	}, &recorded
}

func TestHelmCLIList(t *testing.T) {
	run, calls := recordingRun(`[{"name":"gpu-operator","namespace":"gpu-operator","status":"deployed"},{"name":"nodewright","namespace":"nodewright"}]`, nil)

	got, err := helmCLI{run: run}.list(context.Background())
	if err != nil {
		t.Fatalf("list() error = %v", err)
	}
	want := []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator", Status: "deployed"}, {Name: "nodewright", Namespace: "nodewright"}}
	if !slices.Equal(got, want) {
		t.Errorf("list() = %v, want %v", got, want)
	}
	wantCalls := []helmCall{{
		defaults.K8sCleanupTimeout,
		"list --all-namespaces --output json --deployed --failed --pending --superseded --uninstalling --uninstalled --max 0",
	}}
	if !slices.Equal(*calls, wantCalls) {
		t.Errorf("helm calls = %v, want %v", *calls, wantCalls)
	}
}

func TestHelmCLIValues(t *testing.T) {
	run, calls := recordingRun(`{"driver":{"enabled":true}}`, nil)

	got, err := helmCLI{run: run}.values(context.Background(), helmRelease{Name: "gpu-operator", Namespace: "privileged-gpu-operator"})
	if err != nil {
		t.Fatalf("values() error = %v", err)
	}
	driver, _ := got["driver"].(map[string]any)
	if enabled, _ := driver["enabled"].(bool); !enabled {
		t.Errorf("values() = %v, want driver.enabled=true", got)
	}
	want := []helmCall{{defaults.K8sCleanupTimeout, "get values gpu-operator --namespace privileged-gpu-operator --all --output json"}}
	if !slices.Equal(*calls, want) {
		t.Errorf("helm calls = %v, want %v", *calls, want)
	}
}

func TestHelmCLIManifest(t *testing.T) {
	run, calls := recordingRun("kind: Service\n", nil)

	got, err := helmCLI{run: run}.manifest(context.Background(), helmRelease{Name: "gpu-operator", Namespace: "privileged-gpu-operator"})
	if err != nil {
		t.Fatalf("manifest() error = %v", err)
	}
	if string(got) != "kind: Service\n" {
		t.Errorf("manifest() = %q, want helm's output", got)
	}
	want := []helmCall{{defaults.K8sCleanupTimeout, "get manifest gpu-operator --namespace privileged-gpu-operator"}}
	if !slices.Equal(*calls, want) {
		t.Errorf("helm calls = %v, want %v", *calls, want)
	}
}

// helm uninstall reads helm.sh/resource-policy from the head of each document,
// so it deletes an item of a List whatever the item's own annotations say.
func TestUninstallDeletes(t *testing.T) {
	policy := ""
	const crdVersion, crdKind = "apiextensions.k8s.io/v1", "CustomResourceDefinition"
	service := func(namespace, name string) manifestObject {
		return manifestObject{GroupKind: serviceKind, namespace: namespace, name: name}
	}
	crd := func(name string) manifestObject {
		return manifestObject{GroupKind: customResourceDefinitionKind, name: name}
	}
	tests := []struct {
		name     string
		manifest string
		want     map[manifestObject]bool
		wantErr  bool
	}{
		{name: "empty", want: map[manifestObject]bool{}},
		{
			name: "no namespace is the release's", manifest: manifestDoc("v1", "Service", "op", nil),
			want: map[manifestObject]bool{service("skyhook", "op"): true},
		},
		{
			name:     "its own namespace",
			manifest: "apiVersion: v1\nkind: Service\nmetadata: {name: op, namespace: other}\n",
			want:     map[manifestObject]bool{service("other", "op"): true},
		},
		{
			name: "CRDs are cluster-scoped, and other kinds are ignored",
			manifest: manifestDoc(crdVersion, crdKind, "a.nvidia.com", nil) + manifestDoc("serving.knative.dev/v1", "Service", "op", nil) +
				manifestDoc("v1", "ConfigMap", "op", nil),
			want: map[manifestObject]bool{crd("a.nvidia.com"): true},
		},
		{
			name:     "a policy of any value keeps an object",
			manifest: manifestDoc(crdVersion, crdKind, "a.nvidia.com", &policy) + manifestDoc(crdVersion, crdKind, "b.nvidia.com", nil),
			want:     map[manifestObject]bool{crd("b.nvidia.com"): true},
		},
		{
			name:     "comment-only documents",
			manifest: "---\n# Source: chart/templates/empty.yaml\n" + manifestDoc("v1", "Service", "op", nil) + "---\n",
			want:     map[manifestObject]bool{service("skyhook", "op"): true},
		},
		{
			name: "List items, by the List's own policy",
			manifest: "apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: Service\n  metadata:\n    name: op\n" +
				"    annotations: {helm.sh/resource-policy: keep}\n",
			want: map[manifestObject]bool{service("skyhook", "op"): true},
		},
		{
			name: "List kept by its policy",
			manifest: "apiVersion: v1\nkind: List\nmetadata:\n  annotations: {helm.sh/resource-policy: keep}\nitems:\n" +
				"- apiVersion: v1\n  kind: Service\n  metadata: {name: op}\n",
			want: map[manifestObject]bool{},
		},
		{
			name: "List in a List",
			manifest: "apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: List\n  items:\n  - apiVersion: v1\n    kind: Service\n" +
				"    metadata: {name: op}\n",
			want: map[manifestObject]bool{service("skyhook", "op"): true},
		},
		{
			name:     "typed list whose items omit their kind",
			manifest: "apiVersion: v1\nkind: ServiceList\nitems:\n- metadata: {name: op}\n",
			want:     map[manifestObject]bool{service("skyhook", "op"): true},
		},
		{
			name: "policy beside annotations that are not strings",
			manifest: "apiVersion: v1\nkind: Service\nmetadata:\n  name: op\n  annotations: {helm.sh/resource-policy: keep, wave: -1}\n---\n" +
				"apiVersion: v1\nkind: Service\nmetadata:\n  name: op2\n  annotations: {helm.sh/resource-policy: keep, on: true}\n",
			want: map[manifestObject]bool{},
		},
		{
			name:     "separator glued to the document, as Helm accepts",
			manifest: manifestDoc("v1", "Service", "op", nil) + "---apiVersion: v1\nkind: Service\nmetadata: {name: op2}\n",
			want:     map[manifestObject]bool{service("skyhook", "op"): true, service("skyhook", "op2"): true},
		},
		{name: "malformed", manifest: "kind: [", wantErr: true},
		{name: "annotations that are not a map", manifest: "kind: Service\nmetadata: {annotations: [a]}", wantErr: true},
		{name: "no kind", manifest: "data: {password: hunter2}", wantErr: true},
		{name: "no kind in a list", manifest: "apiVersion: v1\nkind: List\nitems:\n- {apiVersion: v1, data: {password: hunter2}}", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := uninstallDeletes([]byte(tt.manifest), "skyhook")
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("uninstallDeletes() error = %v, which quotes the manifest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("uninstallDeletes() error = %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("uninstallDeletes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHelmCLIUninstall(t *testing.T) {
	run, calls := recordingRun("", nil)

	if err := (helmCLI{run: run}).uninstall(context.Background(), helmRelease{Name: "gpu-operator", Namespace: "gpu-operator"}); err != nil {
		t.Fatalf("uninstall() error = %v", err)
	}
	want := []helmCall{{
		defaults.ClusterCleanupHelmUninstallTimeout + defaults.K8sCleanupTimeout,
		"uninstall gpu-operator --namespace gpu-operator --wait --timeout " + defaults.ClusterCleanupHelmUninstallTimeout.String() + " --debug",
	}}
	if !slices.Equal(*calls, want) {
		t.Errorf("helm calls = %v, want %v", *calls, want)
	}
}

func TestHelmCLIFailures(t *testing.T) {
	runErr := errors.New(errors.ErrCodeTimeout, "helm list did not finish")
	tests := []struct {
		name     string
		out      string
		err      error
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{"command error is returned as is", "", runErr, errors.ErrCodeTimeout, "helm list did not finish"},
		{"malformed output", "not json", nil, errors.ErrCodeInternal, "decode helm list output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, _ := recordingRun(tt.out, tt.err)

			_, err := helmCLI{run: run}.list(context.Background())
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if err == nil || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("list() error = %v, want it to contain %q", err, tt.wantMsg)
			}
			if tt.err != nil && !stderrors.Is(err, tt.err) {
				t.Errorf("list() error = %v, want %v", err, tt.err)
			}
		})
	}
}

func TestHelmCLIPinsKubeTarget(t *testing.T) {
	run, calls := recordingRun(`[]`, nil)
	h := helmCLI{run: run, kubeArgs: helmKubeArgs("/tmp/kubeconfig", "staging")}
	rel := helmRelease{Name: "gpu-operator", Namespace: "gpu-operator"}

	if _, err := h.list(context.Background()); err != nil {
		t.Fatalf("list() error = %v", err)
	}
	if err := h.uninstall(context.Background(), rel); err != nil {
		t.Fatalf("uninstall() error = %v", err)
	}
	if _, err := h.values(context.Background(), rel); err == nil {
		t.Fatal("values() decoded a list as values")
	}
	const pinned = " --kubeconfig /tmp/kubeconfig --kube-context staging"
	if len(*calls) != 3 {
		t.Fatalf("helm calls = %v, want 3", *calls)
	}
	for _, call := range *calls {
		if !strings.HasSuffix(call.args, pinned) {
			t.Errorf("helm %s is not pinned with %q", call.args, pinned)
		}
	}
}

func TestHelmKubeArgs(t *testing.T) {
	tests := []struct {
		name        string
		kubeconfig  string
		kubeContext string
		want        []string
	}{
		{"file and context", "/tmp/kubeconfig", "staging", []string{"--kubeconfig", "/tmp/kubeconfig", "--kube-context", "staging"}},
		{"merged KUBECONFIG", "", "staging", []string{"--kube-context", "staging"}},
		{"in-cluster", "", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := helmKubeArgs(tt.kubeconfig, tt.kubeContext); !slices.Equal(got, tt.want) {
				t.Errorf("helmKubeArgs() = %q, want %q", got, tt.want)
			}
		})
	}
}

func testRegistry(t *testing.T) *recipe.ComponentRegistry {
	t.Helper()
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	return registry
}

func TestOwnedReleaseNames(t *testing.T) {
	registry := testRegistry(t)
	got := ownedReleaseNames(registry)
	for _, name := range []string{"gpu-operator", "gpu-operator-pre", "gpu-operator-post", "gpu-operator-readiness", "skyhook-operator", "dynamo-crds"} {
		if !got[name] {
			t.Errorf("ownedReleaseNames() is missing %q", name)
		}
	}
	if got["team-app"] {
		t.Error(`ownedReleaseNames() contains "team-app", which no component installs`)
	}

	for name, reason := range legacyComponents {
		if reason == "" {
			t.Errorf("legacyComponents[%q] has no reason", name)
		}
		if registry.Get(name) != nil {
			t.Errorf("legacyComponents lists %q, which is still a registry component", name)
		}
	}
}
