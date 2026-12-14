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
	stderrors "errors"
	"testing"
	"testing/synctest"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/measurement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// nodeResourceTopology builds the object the NFD topology-updater publishes
// for nodeName, with the given attributes as name/value pairs.
func nodeResourceTopology(nodeName string, attributes ...string) *unstructured.Unstructured {
	entries := make([]any, 0, len(attributes)/2)
	for i := 0; i+1 < len(attributes); i += 2 {
		entries = append(entries, map[string]any{"name": attributes[i], "value": attributes[i+1]})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "topology.node.k8s.io/v1alpha2",
		"kind":       "NodeResourceTopology",
		"metadata":   map[string]any{"name": nodeName},
		"attributes": entries,
		"zones":      []any{},
	}}
}

// topologyDiscovery serves the given group-version resource lists.
func topologyDiscovery(resources ...*metav1.APIResourceList) *fakediscovery.FakeDiscovery {
	discovery := fakeclient.NewClientset().Discovery().(*fakediscovery.FakeDiscovery)
	discovery.Resources = resources
	return discovery
}

func servedNodeResourceTopologies() *metav1.APIResourceList {
	return &metav1.APIResourceList{
		GroupVersion: "topology.node.k8s.io/v1alpha2",
		APIResources: []metav1.APIResource{{Name: "noderesourcetopologies", Kind: "NodeResourceTopology"}},
	}
}

func topologyDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodeResourceTopologyGVR: "NodeResourceTopologyList"},
		objects...,
	)
}

// failingDiscovery fails every group-version lookup with err.
type failingDiscovery struct{ err error }

func (d failingDiscovery) ServerGroups() (*metav1.APIGroupList, error) { return nil, d.err }

func (d failingDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, d.err
}

func TestCollectTopologyManager(t *testing.T) {
	const node = "gpu-node-1"
	nrtResource := schema.GroupResource{Group: nodeResourceTopologyGVR.Group, Resource: nodeResourceTopologyGVR.Resource}
	failGet := func(err error) func(*dynamicfake.FakeDynamicClient) {
		return func(client *dynamicfake.FakeDynamicClient) {
			client.PrependReactor("get", nodeResourceTopologyGVR.Resource, func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, err
			})
		}
	}

	// Keys, sources and reasons are literals, as the catalog, the docs and
	// constraints spell them, not the collector's constants, so a typo in
	// those fails here.
	tests := []struct {
		name      string
		discovery apiResourceDiscovery
		objects   []runtime.Object
		react     func(*dynamicfake.FakeDynamicClient)
		// noDynamicClient leaves the collector without a dynamic client or a
		// REST config to build one from.
		noDynamicClient bool
		want            map[string]string
	}{
		{
			name:      "policy and scope from the node's NodeResourceTopology",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			objects: []runtime.Object{
				nodeResourceTopology(node, "topologyManagerPolicy", "single-numa-node", "topologyManagerScope", "pod",
					"nodeTopologyPodsFingerprint", "pfp0v001"),
				nodeResourceTopology("other-node", "topologyManagerPolicy", "none", "topologyManagerScope", "container"),
			},
			want: map[string]string{
				"topology-manager-policy": "single-numa-node",
				"topology-manager-scope":  "pod",
				"topology-manager-source": "noderesourcetopology",
			},
		},
		{
			name:      "only the attribute that is present is recorded",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			objects:   []runtime.Object{nodeResourceTopology(node, "topologyManagerPolicy", "best-effort")},
			want: map[string]string{
				"topology-manager-policy": "best-effort",
				"topology-manager-source": "noderesourcetopology",
			},
		},
		{
			name:      "API group not served",
			discovery: topologyDiscovery(),
			want:      unavailable("api-not-installed"),
		},
		{
			name: "group version served without NodeResourceTopologies",
			discovery: topologyDiscovery(&metav1.APIResourceList{
				GroupVersion: "topology.node.k8s.io/v1alpha2",
				APIResources: []metav1.APIResource{{Name: "somethingelse", Kind: "SomethingElse"}},
			}),
			want: unavailable("api-not-installed"),
		},
		{
			name:      "no NodeResourceTopology for this node",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			objects:   []runtime.Object{nodeResourceTopology("other-node", "topologyManagerPolicy", "none")},
			want:      unavailable("not-found"),
		},
		{
			name:      "NodeResourceTopology without the attributes",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			objects:   []runtime.Object{nodeResourceTopology(node, "nodeTopologyPodsFingerprint", "pfp0v001")},
			want:      unavailable("attributes-missing"),
		},
		{
			name:      "malformed attributes",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			objects: []runtime.Object{&unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "topology.node.k8s.io/v1alpha2",
				"kind":       "NodeResourceTopology",
				"metadata":   map[string]any{"name": node},
				"attributes": "topologyManagerPolicy=none",
			}}},
			want: unavailable("attributes-missing"),
		},
		{
			name:      "reading the object is forbidden",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			react:     failGet(apierrors.NewForbidden(nrtResource, node, stderrors.New("denied"))),
			want:      unavailable("forbidden"),
		},
		{
			name:      "reading the object fails",
			discovery: topologyDiscovery(servedNodeResourceTopologies()),
			react:     failGet(apierrors.NewInternalError(stderrors.New("etcd unavailable"))),
			want:      unavailable("error"),
		},
		{
			name:      "discovery fails",
			discovery: failingDiscovery{err: apierrors.NewServiceUnavailable("aggregator down")},
			want:      unavailable("error"),
		},
		{
			name: "no discovery client",
			want: unavailable("error"),
		},
		{
			name:            "no dynamic client",
			discovery:       topologyDiscovery(servedNodeResourceTopologies()),
			noDynamicClient: true,
			want:            unavailable("error"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NODE_NAME", node)
			client := topologyDynamicClient(tt.objects...)
			if tt.react != nil {
				tt.react(client)
			}
			collector := &Collector{DynamicClient: client}
			if tt.noDynamicClient {
				collector = &Collector{}
			}

			got, err := collector.collectTopologyManager(context.Background(), tt.discovery)
			require.NoError(t, err)
			assert.Equal(t, tt.want, readingStrings(got))
			for key := range got {
				assert.NoError(t, measurement.ValidatePath("K8s.node."+key), key)
			}
		})
	}
}

func TestCollectTopologyManagerCancelled(t *testing.T) {
	t.Setenv("NODE_NAME", "gpu-node-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	collector := &Collector{DynamicClient: topologyDynamicClient()}
	got, err := collector.collectTopologyManager(ctx, topologyDiscovery(servedNodeResourceTopologies()))
	require.Error(t, err)
	assert.True(t, errors.IsTransient(err), "a cancelled read must stop the collection, got %v", err)
	assert.Nil(t, got)
}

// cancelingDiscovery cancels the collection's context while discovery is in
// flight, as an expiring collector timeout would.
type cancelingDiscovery struct{ cancel context.CancelFunc }

func (d cancelingDiscovery) ServerGroups() (*metav1.APIGroupList, error) {
	d.cancel()
	return nil, context.Canceled
}

func (d cancelingDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	d.cancel()
	return nil, context.Canceled
}

// TestCollectTopologyManagerCanceledDuringRead checks that a context that ends
// while discovery or the read is in flight stops the collection rather than
// being recorded as an unavailable reason.
func TestCollectTopologyManagerCanceledDuringRead(t *testing.T) {
	t.Setenv("NODE_NAME", "gpu-node-1")

	t.Run("discovery", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		collector := &Collector{DynamicClient: topologyDynamicClient()}
		got, err := collector.collectTopologyManager(ctx, cancelingDiscovery{cancel: cancel})
		require.Error(t, err)
		assert.True(t, errors.IsTransient(err), "got %v", err)
		assert.Nil(t, got)
	})

	t.Run("object read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := topologyDynamicClient()
		client.PrependReactor("get", nodeResourceTopologyGVR.Resource, func(ktesting.Action) (bool, runtime.Object, error) {
			cancel()
			return true, nil, context.Canceled
		})
		collector := &Collector{DynamicClient: client}
		got, err := collector.collectTopologyManager(ctx, topologyDiscovery(servedNodeResourceTopologies()))
		require.Error(t, err)
		assert.True(t, errors.IsTransient(err), "got %v", err)
		assert.Nil(t, got)
	})
}

// TestCollectStopsWhenTopologyReadIsCanceled checks that a collector deadline
// expiring during the NodeResourceTopology read fails the collection, rather
// than returning a measurement without the Topology Manager keys. The read
// cancels only once every other sub-collector has returned, so the error can
// come only from the Topology Manager goroutine.
func TestCollectStopsWhenTopologyReadIsCanceled(t *testing.T) {
	t.Setenv("NODE_NAME", testNodeName)
	synctest.Test(t, func(t *testing.T) {
		collector := createTestCollector()
		discovery := collector.ClientSet.Discovery().(*fakediscovery.FakeDiscovery)
		discovery.Resources = append(discovery.Resources, servedNodeResourceTopologies())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := topologyDynamicClient(nodeResourceTopology(testNodeName, "topologyManagerPolicy", "restricted"))
		client.PrependReactor("get", nodeResourceTopologyGVR.Resource, func(ktesting.Action) (bool, runtime.Object, error) {
			synctest.Wait()
			cancel()
			return true, nil, context.Canceled
		})
		collector.DynamicClient = client

		m, err := collector.collectWithinDeadline(ctx, t.Context())
		require.Error(t, err)
		assert.True(t, errors.IsTransient(err), "got %v", err)
		assert.Nil(t, m)
	})
}

// TestCollectTopologyManagerWithoutNodeName checks the absence the docs
// describe: with no node name, K8s.node is empty, the Topology Manager keys
// included, even where a NodeResourceTopology would answer.
func TestCollectTopologyManagerWithoutNodeName(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	t.Setenv("KUBERNETES_NODE_NAME", "")
	t.Setenv("HOSTNAME", "")
	collector := createTestCollector()
	discovery := collector.ClientSet.Discovery().(*fakediscovery.FakeDiscovery)
	discovery.Resources = append(discovery.Resources, servedNodeResourceTopologies())
	collector.DynamicClient = topologyDynamicClient(
		nodeResourceTopology(testNodeName, "topologyManagerPolicy", "restricted"))

	m, err := collector.Collect(context.Background())
	require.NoError(t, err)
	node := m.GetSubtype("node")
	require.NotNil(t, node)
	assert.Empty(t, node.Data)
}

// TestCollectRecordsTopologyManagerOnNode checks that the readings land in the
// node subtype next to the readings collectNode takes from the Node object.
func TestCollectRecordsTopologyManagerOnNode(t *testing.T) {
	t.Setenv("NODE_NAME", testNodeName)
	collector := createTestCollector()
	discovery := collector.ClientSet.Discovery().(*fakediscovery.FakeDiscovery)
	discovery.Resources = append(discovery.Resources, servedNodeResourceTopologies())
	collector.DynamicClient = topologyDynamicClient(
		nodeResourceTopology(testNodeName, "topologyManagerPolicy", "restricted", "topologyManagerScope", "container"))

	m, err := collector.Collect(context.Background())
	require.NoError(t, err)
	node := m.GetSubtype("node")
	require.NotNil(t, node)
	got := readingStrings(node.Data)
	assert.Equal(t, "eks", got["provider"])
	assert.Equal(t, "restricted", got["topology-manager-policy"])
	assert.Equal(t, "container", got["topology-manager-scope"])
	assert.Equal(t, "noderesourcetopology", got["topology-manager-source"])
	assert.NotContains(t, got, "topology-manager-unavailable")
	for key := range node.Data {
		assert.NoError(t, measurement.ValidatePath("K8s.node."+key), key)
	}
}

// unavailable is what the collector records when no source answers.
func unavailable(reason string) map[string]string {
	return map[string]string{
		"topology-manager-source":      "unavailable",
		"topology-manager-unavailable": reason,
	}
}

func readingStrings(data map[string]measurement.Reading) map[string]string {
	if data == nil {
		return nil
	}
	out := make(map[string]string, len(data))
	for key, reading := range data {
		out[key] = reading.String()
	}
	return out
}
