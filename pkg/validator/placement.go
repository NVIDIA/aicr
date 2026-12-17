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

package validator

import (
	"context"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s/pod"
)

// excludeControlPlaneNodes decides whether this phase's validator Jobs must
// avoid control-plane nodes. A failed lookup leaves them without the exclusion.
func excludeControlPlaneNodes(ctx context.Context, cs kubernetes.Interface, phase Phase) bool {
	ok, err := hasUsableWorkerNode(ctx, cs)
	if err != nil {
		// A canceled run is reported by the caller; only a lookup failure
		// under a live parent context, its own deadline included, warns.
		if ctx.Err() == nil {
			attrs := []any{"phase", phase, "error", err}
			if apierrors.IsForbidden(err) {
				attrs = append(attrs, "hint", "grant the identity running aicr validate 'list' on nodes")
			}
			slog.Warn("node lookup failed; validator Jobs are not kept off control-plane nodes", attrs...)
		}
		return false
	}
	slog.Debug("control-plane exclusion for validator Jobs", "phase", phase, "enabled", ok, "label", defaults.ControlPlaneNodeLabelKey)
	return ok
}

// hasUsableWorkerNode reports whether a Ready, uncordoned node without
// defaults.ControlPlaneNodeLabelKey exists.
func hasUsableWorkerNode(ctx context.Context, cs kubernetes.Interface) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, defaults.ControlPlaneNodeLookupTimeout)
	defer cancel()

	opts := metav1.ListOptions{
		LabelSelector: "!" + defaults.ControlPlaneNodeLabelKey,
		Limit:         defaults.TopologyListPageSize,
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "node lookup interrupted")
		}
		list, err := cs.CoreV1().Nodes().List(ctx, opts)
		switch {
		case apierrors.IsForbidden(err):
			return false, errors.Wrap(errors.ErrCodeUnauthorized, "caller may not list nodes", err)
		case err != nil:
			return false, errors.Wrap(pod.APIErrorCode(ctx, err), "failed to list nodes", err)
		}
		// Re-checked because a server or proxy may ignore the label selector.
		for i := range list.Items {
			n := &list.Items[i]
			if _, cp := n.Labels[defaults.ControlPlaneNodeLabelKey]; !cp && nodeReadySchedulable(n) {
				return true, nil
			}
		}
		if list.Continue == "" {
			return false, nil
		}
		opts.Continue = list.Continue
	}
}

// nodeReadySchedulable reports whether the node is Ready and not cordoned.
// Copied from validators/internal/allocmode, which pkg/ cannot import.
func nodeReadySchedulable(node *corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
