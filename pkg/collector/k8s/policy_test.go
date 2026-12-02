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

package k8s

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"testing"

	"aicr.run/pkg/measurement"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

// createMockClusterPolicy creates a cluster-scoped ClusterPolicy test object.
func createMockClusterPolicy(name string) *unstructured.Unstructured {
	policy := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "nvidia.com/v1",
			"kind":       "ClusterPolicy",
			"metadata": map[string]any{
				"name": name,
			},
			"spec": map[string]any{
				"operator": map[string]any{
					"defaultRuntime": "containerd",
				},
				"driver": map[string]any{
					"enabled": true,
					"version": "550.54.15",
				},
			},
		},
	}
	return policy
}

// Helper to create test collector with mocked clients
func createTestPolicyCollector() *Collector {
	// Create fake node for provider testing
	fakeNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Spec: corev1.NodeSpec{
			ProviderID: "aws:///us-west-2a/i-0123456789abcdef0",
		},
	}

	// Create fake kubernetes client
	fakeK8sClient := fakeclient.NewClientset(fakeNode)
	fakeDiscovery := fakeK8sClient.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDiscovery.FakedServerVersion = &version.Info{
		GitVersion: "v1.28.0",
		Platform:   "linux/amd64",
		GoVersion:  "go1.20.7",
	}

	// Set up API resources for ClusterPolicy
	clusterPolicyResource := metav1.APIResource{
		Name:         "clusterpolicies",
		SingularName: "clusterpolicy",
		Namespaced:   false,
		Kind:         "ClusterPolicy",
	}

	fakeDiscovery.Resources = []*metav1.APIResourceList{
		{
			GroupVersion: "nvidia.com/v1",
			APIResources: []metav1.APIResource{clusterPolicyResource},
		},
	}

	// Create a simple rest config for dynamic client
	restConfig := &rest.Config{}

	return &Collector{
		ClientSet:  fakeK8sClient,
		RestConfig: restConfig,
	}
}

type preferredResourceDiscovery struct {
	*fakediscovery.FakeDiscovery
	resources []*metav1.APIResourceList
	cancel    context.CancelFunc
	err       error
}

func (d *preferredResourceDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	if d.cancel != nil {
		d.cancel()
	}
	return d.resources, d.err
}

func clusterPolicyResourceList(groupVersion string) *metav1.APIResourceList {
	return &metav1.APIResourceList{
		GroupVersion: groupVersion,
		APIResources: []metav1.APIResource{
			{
				Name: "clusterpolicies",
				Kind: "ClusterPolicy",
			},
		},
	}
}

func policyTestCollector(objects ...runtime.Object) *Collector {
	return &Collector{
		DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{
				{Group: "nvidia.com", Version: "v1", Resource: "clusterpolicies"}:   "ClusterPolicyList",
				{Group: "example.test", Version: "v1", Resource: "clusterpolicies"}: "ClusterPolicyList",
			},
			objects...,
		),
	}
}

func TestPolicyCollector_Collect(t *testing.T) {
	t.Setenv("NODE_NAME", "test-node")

	// This test validates the structure when policies are found
	// Note: The dynamic client discovery is complex to mock fully,
	// so we're testing the parsing logic and structure
	ctx := context.TODO()

	collector := createTestPolicyCollector()

	m, err := collector.Collect(ctx)
	assert.NoError(t, err)
	assert.NotNil(t, m)
	assert.Equal(t, measurement.TypeK8s, m.Type)

	// Find the policy subtype
	var policySubtype *measurement.Subtype
	for i := range m.Subtypes {
		if m.Subtypes[i].Name == "policy" {
			policySubtype = &m.Subtypes[i]
			break
		}
	}
	assert.NotNil(t, policySubtype, "Expected to find policy subtype")
	// With our mock setup, we expect empty policies since we can't fully mock dynamic client
	assert.NotNil(t, policySubtype.Data)
}

func TestPolicyCollector_EmptyCluster(t *testing.T) {
	// Test behavior when no policies exist
	ctx := context.TODO()

	collector := createTestPolicyCollector()

	policies, err := collector.collectClusterPolicies(ctx, collector.ClientSet.Discovery())
	assert.NoError(t, err)
	assert.NotNil(t, policies)
	assert.Len(t, policies, 1, "Expected only the installedBy reading in an empty cluster")
	assert.Contains(t, policies, PolicyKeyInstalledBy)
}

func TestPolicyCollector_WithCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.TODO())
	cancel() // Cancel immediately

	collector := createTestPolicyCollector()

	m, err := collector.Collect(ctx)
	assert.Error(t, err)
	assert.Nil(t, m)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestPolicyCollector_CollectsDiscoveredClusterPolicy(t *testing.T) {
	policy := createMockClusterPolicy("gpu-operator")
	policyDiscovery := &preferredResourceDiscovery{
		FakeDiscovery: &fakediscovery.FakeDiscovery{},
		resources: []*metav1.APIResourceList{
			clusterPolicyResourceList("nvidia.com/v1"),
		},
	}
	collector := policyTestCollector(policy)

	data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
	if err != nil {
		t.Fatalf("collectClusterPolicies() error = %v", err)
	}

	assert.Equal(t, "containerd", data["operator.defaultRuntime"].Any())
	assert.Equal(t, "true", data["driver.enabled"].Any())
	assert.Equal(t, "550.54.15", data["driver.version"].Any())
}

func TestPolicyCollector_PartialDiscoveryListFailureKeepsSuccessfulData(t *testing.T) {
	policy := createMockClusterPolicy("gpu-operator")
	policyDiscovery := &preferredResourceDiscovery{
		FakeDiscovery: &fakediscovery.FakeDiscovery{},
		resources: []*metav1.APIResourceList{
			clusterPolicyResourceList("nvidia.com/v1"),
			clusterPolicyResourceList("example.test/v1"),
		},
	}
	collector := policyTestCollector(policy)
	collector.DynamicClient.(*dynamicfake.FakeDynamicClient).PrependReactor(
		"list",
		"clusterpolicies",
		func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetResource().Group == "example.test" {
				return true, nil, stderrors.New("temporary list failure")
			}
			return false, nil, nil
		},
	)

	data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
	if err != nil {
		t.Fatalf("collectClusterPolicies() error = %v", err)
	}

	assert.Equal(t, "containerd", data["operator.defaultRuntime"].Any())
	assert.Equal(t, "true", data["driver.enabled"].Any())
}

func TestPolicyCollector_DiscoveryCancellationPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	policyDiscovery := &preferredResourceDiscovery{
		FakeDiscovery: &fakediscovery.FakeDiscovery{},
		cancel:        cancel,
		err:           context.DeadlineExceeded,
	}
	collector := policyTestCollector()

	_, err := collector.collectClusterPolicies(ctx, policyDiscovery)
	if err == nil {
		t.Fatal("collectClusterPolicies() error = nil, want timeout")
	}
	assert.ErrorIs(t, err, context.Canceled)
}

func TestPolicyCollector_DiscoveryFailureWithoutResourcesIsIgnored(t *testing.T) {
	policyDiscovery := &preferredResourceDiscovery{
		FakeDiscovery: &fakediscovery.FakeDiscovery{},
		err:           stderrors.New("discovery unavailable"),
	}
	collector := policyTestCollector()

	data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
	if err != nil {
		t.Fatalf("collectClusterPolicies() error = %v", err)
	}
	assert.Len(t, data, 1)
	assert.Equal(t, InstalledByUnknown, data[PolicyKeyInstalledBy].Any())
}

// TestPolicyCollector_InstalledByAfterPartialDiscovery fails when a failed
// discovery that may have hidden the nvidia.com group reads as "no
// ClusterPolicy", or when one that names only other groups reads as unknown.
func TestPolicyCollector_InstalledByAfterPartialDiscovery(t *testing.T) {
	groupFailure := func(group string) error {
		return &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
			{Group: group, Version: "v1"}: stderrors.New("stale aggregated API"),
		}}
	}
	other := []*metav1.APIResourceList{clusterPolicyResourceList("example.test/v1")}
	tests := []struct {
		name      string
		resources []*metav1.APIResourceList
		err       error
		want      string
	}{
		{name: "unnamed failure, NVIDIA group missing",
			resources: other, err: stderrors.New("group discovery failed"), want: InstalledByUnknown},
		{name: "unnamed failure, NVIDIA group present",
			resources: []*metav1.APIResourceList{clusterPolicyResourceList("nvidia.com/v1")},
			err:       stderrors.New("group discovery failed"), want: InstalledByNone},
		{name: "NVIDIA group named as failed",
			resources: other, err: groupFailure("nvidia.com"), want: InstalledByUnknown},
		{name: "only another group named as failed",
			resources: other, err: groupFailure("metrics.k8s.io"), want: InstalledByNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyDiscovery := &preferredResourceDiscovery{
				FakeDiscovery: &fakediscovery.FakeDiscovery{},
				resources:     tt.resources,
				err:           tt.err,
			}
			data, err := policyTestCollector().collectClusterPolicies(context.Background(), policyDiscovery)
			if err != nil {
				t.Fatalf("collectClusterPolicies() error = %v", err)
			}
			if got := data[PolicyKeyInstalledBy].Any(); got != tt.want {
				t.Errorf("%s = %v, want %s", PolicyKeyInstalledBy, got, tt.want)
			}
		})
	}
}

func TestPolicyCollector_MalformedDiscoveryAndPolicyAreSkipped(t *testing.T) {
	policy := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "nvidia.com/v1",
			"kind":       "ClusterPolicy",
			"metadata":   map[string]any{"name": "incomplete"},
		},
	}
	policyDiscovery := &preferredResourceDiscovery{
		FakeDiscovery: &fakediscovery.FakeDiscovery{},
		resources: []*metav1.APIResourceList{
			{GroupVersion: "not a group version"},
			{
				GroupVersion: "nvidia.com/v1",
				APIResources: []metav1.APIResource{
					{Name: "clusterpolicies/status", Kind: "ClusterPolicy"},
					{Name: "other", Kind: "Other"},
					{Name: "clusterpolicies", Kind: "ClusterPolicy"},
				},
			},
		},
	}
	collector := policyTestCollector(policy)

	data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
	if err != nil {
		t.Fatalf("collectClusterPolicies() error = %v", err)
	}
	// The spec-less policy adds no spec keys, but it is still an unlabeled
	// NVIDIA ClusterPolicy.
	assert.Len(t, data, 1)
	assert.Equal(t, InstalledByForeign, data[PolicyKeyInstalledBy].Any())
}

func TestPolicyCollector_ParsesClusterPolicySpec(t *testing.T) {
	// Test the spec parsing logic in isolation
	policy := createMockClusterPolicy("test-policy")

	// Extract spec
	spec, found, err := unstructured.NestedMap(policy.Object, "spec")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.NotNil(t, spec)

	// Verify spec contains expected fields
	operator, found, err := unstructured.NestedMap(spec, "operator")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "containerd", operator["defaultRuntime"])

	driver, found, err := unstructured.NestedMap(spec, "driver")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, true, driver["enabled"])
	assert.Equal(t, "550.54.15", driver["version"])
}

func TestFlattenSpec(t *testing.T) {
	tests := []struct {
		name     string
		data     map[string]any
		prefix   string
		expected map[string]string
	}{
		{
			name: "simple string",
			data: map[string]any{
				"version": "550.54.15",
			},
			expected: map[string]string{
				"version": "550.54.15",
			},
		},
		{
			name: "nested map",
			data: map[string]any{
				"driver": map[string]any{
					"version": "580.82.07",
					"enabled": true,
				},
			},
			expected: map[string]string{
				"driver.version": "580.82.07",
				"driver.enabled": "true",
			},
		},
		{
			name: "bool value",
			data: map[string]any{
				"enabled": true,
			},
			expected: map[string]string{
				"enabled": "true",
			},
		},
		{
			name: "float64 value",
			data: map[string]any{
				"ratio": float64(3.14),
			},
			expected: map[string]string{
				"ratio": "3.14",
			},
		},
		{
			name: "int value",
			data: map[string]any{
				"count": 42,
			},
			expected: map[string]string{
				"count": "42",
			},
		},
		{
			name: "array value",
			data: map[string]any{
				"items": []any{"a", "b", "c"},
			},
			expected: map[string]string{
				"items": `["a","b","c"]`,
			},
		},
		{
			name: "empty array ignored",
			data: map[string]any{
				"items": []any{},
			},
			expected: map[string]string{},
		},
		{
			name:   "with prefix",
			prefix: "spec",
			data: map[string]any{
				"version": "1.0",
			},
			expected: map[string]string{
				"spec.version": "1.0",
			},
		},
		{
			name: "deep nesting",
			data: map[string]any{
				"a": map[string]any{
					"b": map[string]any{
						"c": "deep",
					},
				},
			},
			expected: map[string]string{
				"a.b.c": "deep",
			},
		},
		{
			name: "default type",
			data: map[string]any{
				"unknown": int64(99),
			},
			expected: map[string]string{
				"unknown": "99",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := make(map[string]measurement.Reading)
			flattenSpec(tt.data, tt.prefix, result)

			if len(result) != len(tt.expected) {
				t.Fatalf("got %d readings, want %d", len(result), len(tt.expected))
			}

			for key, wantVal := range tt.expected {
				got, exists := result[key]
				if !exists {
					t.Errorf("missing key %q", key)
					continue
				}
				if got.Any() != wantVal {
					t.Errorf("key %q = %v, want %q", key, got.Any(), wantVal)
				}
			}
		})
	}
}

func TestPolicyCollector_SpecSerialization(t *testing.T) {
	// Test that spec can be properly serialized to JSON
	policy := createMockClusterPolicy("test-policy")

	spec, found, err := unstructured.NestedMap(policy.Object, "spec")
	assert.NoError(t, err)
	assert.True(t, found)

	// Serialize to JSON
	specJSON, err := json.Marshal(spec)
	assert.NoError(t, err)
	assert.NotEmpty(t, specJSON)

	// Deserialize and verify
	var deserializedSpec map[string]any
	err = json.Unmarshal(specJSON, &deserializedSpec)
	assert.NoError(t, err)
	assert.NotNil(t, deserializedSpec)
}

// TestPolicyCollector_InstalledBy fails when the installedBy reading does not
// tell an AICR-labeled NVIDIA ClusterPolicy from an unlabeled or otherwise
// labeled one, reads anything but none without one, reads none when the
// NVIDIA list failed, or reads unknown when only another group's list failed.
func TestPolicyCollector_InstalledBy(t *testing.T) {
	labeledAs := func(name, value string) *unstructured.Unstructured {
		p := createMockClusterPolicy(name)
		p.SetLabels(map[string]string{InstalledByLabel: value})
		return p
	}
	labeled := func(name string) *unstructured.Unstructured { return labeledAs(name, InstalledByAICR) }
	kyverno := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.test/v1", "kind": "ClusterPolicy",
		"metadata": map[string]any{"name": "require-labels"},
		"spec":     map[string]any{"background": true},
	}}
	tests := []struct {
		name      string
		objects   []runtime.Object
		failGroup string
		want      string
	}{
		{name: "no NVIDIA ClusterPolicy", objects: []runtime.Object{kyverno}, want: InstalledByNone},
		{name: "AICR-labeled", objects: []runtime.Object{labeled("cluster-policy"), kyverno}, want: InstalledByAICR},
		{name: "unlabeled", objects: []runtime.Object{createMockClusterPolicy("cluster-policy")}, want: InstalledByForeign},
		{name: "one unlabeled among labeled", objects: []runtime.Object{labeled("a"), createMockClusterPolicy("b")}, want: InstalledByForeign},
		{name: "labeled with another value", objects: []runtime.Object{labeledAs("cluster-policy", "mistral")}, want: InstalledByForeign},
		{name: "NVIDIA list failure", objects: []runtime.Object{labeled("cluster-policy")}, failGroup: "nvidia.com", want: InstalledByUnknown},
		{name: "other group's list failure", objects: []runtime.Object{labeled("cluster-policy"), kyverno}, failGroup: "example.test", want: InstalledByAICR},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyDiscovery := &preferredResourceDiscovery{
				FakeDiscovery: &fakediscovery.FakeDiscovery{},
				resources: []*metav1.APIResourceList{
					clusterPolicyResourceList("nvidia.com/v1"),
					clusterPolicyResourceList("example.test/v1"),
				},
			}
			collector := policyTestCollector(tt.objects...)
			if tt.failGroup != "" {
				collector.DynamicClient.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "clusterpolicies",
					func(action ktesting.Action) (bool, runtime.Object, error) {
						if action.GetResource().Group == tt.failGroup {
							return true, nil, stderrors.New("forbidden")
						}
						return false, nil, nil
					})
			}
			data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
			if err != nil {
				t.Fatalf("collectClusterPolicies() error = %v", err)
			}
			reading, ok := data[PolicyKeyInstalledBy]
			if !ok {
				t.Fatalf("no %s reading", PolicyKeyInstalledBy)
			}
			if got := reading.Any(); got != tt.want {
				t.Errorf("%s = %v, want %s", PolicyKeyInstalledBy, got, tt.want)
			}
		})
	}
}

func TestPolicyCollector_InstalledByWithoutClusterPolicyAPI(t *testing.T) {
	collector := policyTestCollector()
	policyDiscovery := &preferredResourceDiscovery{FakeDiscovery: &fakediscovery.FakeDiscovery{},
		resources: []*metav1.APIResourceList{{GroupVersion: "v1"}}}
	data, err := collector.collectClusterPolicies(context.Background(), policyDiscovery)
	if err != nil {
		t.Fatalf("collectClusterPolicies() error = %v", err)
	}
	if got := data[PolicyKeyInstalledBy].Any(); got != InstalledByNone {
		t.Errorf("%s = %v, want %s", PolicyKeyInstalledBy, got, InstalledByNone)
	}
}
