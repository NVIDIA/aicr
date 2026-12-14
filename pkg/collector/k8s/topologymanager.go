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
	"log/slog"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/measurement"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// The node subtype keys. Policy and scope are recorded only when the
	// source carries them: a placeholder such as "unknown" would satisfy a
	// constraint like "!= single-numa-node", while an absent key evaluates as
	// NotFound.
	keyTopologyManagerPolicy      = "topology-manager-policy"
	keyTopologyManagerScope       = "topology-manager-scope"
	keyTopologyManagerSource      = "topology-manager-source"
	keyTopologyManagerUnavailable = "topology-manager-unavailable"

	topologyManagerSourceNRT         = "noderesourcetopology"
	topologyManagerSourceUnavailable = "unavailable"

	// Reasons recorded under keyTopologyManagerUnavailable.
	topologyManagerAPINotInstalled   = "api-not-installed"
	topologyManagerNotFound          = "not-found"
	topologyManagerAttributesMissing = "attributes-missing"
	topologyManagerForbidden         = "forbidden"
	topologyManagerReadError         = "error"

	// The NFD topology-updater names each NodeResourceTopology after its node
	// and sets these attributes, by default from the running kubelet's
	// configuration.
	nrtAttributeTopologyManagerPolicy = "topologyManagerPolicy"
	nrtAttributeTopologyManagerScope  = "topologyManagerScope"
)

// nodeResourceTopologyGVR is pinned to v1alpha2: v1alpha1 objects carry no
// attributes.
var nodeResourceTopologyGVR = schema.GroupVersionResource{
	Group:    "topology.node.k8s.io",
	Version:  "v1alpha2",
	Resource: "noderesourcetopologies",
}

// collectTopologyManager reads the kubelet Topology Manager policy and scope
// of the agent's node from the node's NodeResourceTopology, which the NFD
// topology-updater publishes. When nothing answers, the source is recorded as
// unavailable with the reason, and the policy and scope keys stay absent.
// Without a node name it records nothing, and the node subtype stays empty.
//
// Only a canceled or expired context returns an error, so the caller can
// stop the collection; every other failure is recorded as a reason.
func (k *Collector) collectTopologyManager(
	ctx context.Context,
	discoveryClient apiResourceDiscovery,
) (map[string]measurement.Reading, error) {

	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout, "topology manager collection cancelled", err)
	}
	nodeName := GetNodeName()
	if nodeName == "" {
		// collectNode reports the missing node name. There is no node to
		// describe, so every key stays absent, as measurement-api.md says.
		return map[string]measurement.Reading{}, nil
	}

	attributes, reason, err := k.readNodeResourceTopologyAttributes(ctx, discoveryClient, nodeName)
	if err != nil {
		return nil, err
	}
	data := make(map[string]measurement.Reading)
	if policy := attributes[nrtAttributeTopologyManagerPolicy]; policy != "" {
		data[keyTopologyManagerPolicy] = measurement.Str(policy)
	}
	if scope := attributes[nrtAttributeTopologyManagerScope]; scope != "" {
		data[keyTopologyManagerScope] = measurement.Str(scope)
	}
	if reason == "" && len(data) == 0 {
		reason = topologyManagerAttributesMissing
	}
	if reason != "" {
		data[keyTopologyManagerSource] = measurement.Str(topologyManagerSourceUnavailable)
		data[keyTopologyManagerUnavailable] = measurement.Str(reason)
		return data, nil
	}
	data[keyTopologyManagerSource] = measurement.Str(topologyManagerSourceNRT)
	return data, nil
}

// readNodeResourceTopologyAttributes returns the string attributes of the
// NodeResourceTopology named nodeName, or the reason it could not be read.
func (k *Collector) readNodeResourceTopologyAttributes(
	ctx context.Context,
	discoveryClient apiResourceDiscovery,
	nodeName string,
) (map[string]string, string, error) {

	if discoveryClient == nil {
		slog.Warn("NodeResourceTopology discovery client unavailable")
		return nil, topologyManagerReadError, nil
	}
	resources, err := discoveryClient.ServerResourcesForGroupVersion(nodeResourceTopologyGVR.GroupVersion().String())
	switch {
	case apierrors.IsNotFound(err):
		return nil, topologyManagerAPINotInstalled, nil
	case err != nil || resources == nil:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", errors.Wrap(errors.ErrCodeTimeout, "NodeResourceTopology discovery cancelled", ctxErr)
		}
		slog.Warn("failed to discover the NodeResourceTopology API", slog.Any("error", err))
		return nil, topologyManagerReadError, nil
	}
	if !servesResource(resources, nodeResourceTopologyGVR.Resource) {
		return nil, topologyManagerAPINotInstalled, nil
	}

	dynamicClient, err := k.getDynamicClient()
	if err != nil {
		slog.Warn("failed to initialize dynamic client for NodeResourceTopology", slog.String("error", err.Error()))
		return nil, topologyManagerReadError, nil
	}
	obj, err := dynamicClient.Resource(nodeResourceTopologyGVR).Get(ctx, nodeName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, topologyManagerNotFound, nil
	case apierrors.IsForbidden(err):
		slog.Warn("not allowed to read the node's NodeResourceTopology",
			slog.String("node", nodeName), slog.String("error", err.Error()))
		return nil, topologyManagerForbidden, nil
	case err != nil || obj == nil:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", errors.Wrap(errors.ErrCodeTimeout, "NodeResourceTopology read cancelled", ctxErr)
		}
		slog.Warn("failed to read the node's NodeResourceTopology",
			slog.String("node", nodeName), slog.Any("error", err))
		return nil, topologyManagerReadError, nil
	}

	entries, _, err := unstructured.NestedSlice(obj.Object, "attributes")
	if err != nil {
		slog.Warn("NodeResourceTopology attributes are malformed",
			slog.String("node", nodeName), slog.String("error", err.Error()))
		return nil, topologyManagerAttributesMissing, nil
	}
	attributes := make(map[string]string, len(entries))
	for _, entry := range entries {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := fields["name"].(string)
		value, _ := fields["value"].(string)
		if name != "" {
			attributes[name] = value
		}
	}
	return attributes, "", nil
}

func servesResource(resources *metav1.APIResourceList, name string) bool {
	for _, resource := range resources.APIResources {
		if resource.Name == name {
			return true
		}
	}
	return false
}
