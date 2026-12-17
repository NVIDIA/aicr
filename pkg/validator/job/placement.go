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

package job

import (
	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/defaults"
)

// requireNonControlPlaneNode sets the required NodeAffinity that excludes
// control-plane nodes. a is BuildJobPlan output, which never carries a
// required node term, so the term is set rather than merged.
func requireNonControlPlaneNode(a *corev1.Affinity) {
	if a.NodeAffinity == nil {
		a.NodeAffinity = &corev1.NodeAffinity{}
	}
	a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key:      defaults.ControlPlaneNodeLabelKey,
				Operator: corev1.NodeSelectorOpDoesNotExist,
			}},
		}},
	}
}
