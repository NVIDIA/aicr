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
	"fmt"
	"slices"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/validators"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CheckGPUOperatorHealth validates CNCF requirement #1: GPU Management.
// Verifies GPU operator deployment, ClusterPolicy state=ready, and DCGM exporter DaemonSet.
func CheckGPUOperatorHealth(ctx *validators.Context) error {
	if ctx.Clientset == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "kubernetes client is not available")
	}

	// The recipe can install gpu-operator outside its default namespace.
	namespace, source := resolveComponentNamespace(ctx, gpuOperatorComponent, defaults.GPUOperatorNamespace)
	recordComponentNamespace(ctx, "GPU operator namespace", namespace, source)

	// 1. GPU Operator Deployment running
	// Check by listing deployments with the gpu-operator label in the namespace.
	deploys, err := ctx.Clientset.AppsV1().Deployments(namespace).List(ctx.Ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=gpu-operator",
	})
	switch {
	case err != nil || len(deploys.Items) == 0:
		// Fallback: try exact name match.
		if verifyErr := verifyDeploymentAvailable(ctx, namespace, "gpu-operator"); verifyErr != nil {
			return errors.Wrap(errors.ErrCodeNotFound, fmt.Sprintf("GPU operator deployment not found in namespace %s "+
				"(checked label app.kubernetes.io/name=gpu-operator and exact name)", namespace), verifyErr)
		}
	case !slices.ContainsFunc(deploys.Items, func(d appsv1.Deployment) bool { return d.Status.AvailableReplicas >= 1 }):
		// A labeled Deployment must be available too, as the exact-name fallback
		// requires through getDeploymentIfAvailable.
		return errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"GPU operator deployment not available in namespace %s: none of the %d Deployments labeled "+
				"app.kubernetes.io/name=gpu-operator has an available replica", namespace, len(deploys.Items)))
	}

	// 2. ClusterPolicy state = ready (dynamic client — CRD type)
	dynClient, err := getDynamicClient(ctx)
	if err != nil {
		return err
	}
	cp, err := dynClient.Resource(clusterPolicyGVR).Get(ctx.Ctx, clusterPolicyName, metav1.GetOptions{})
	if err != nil {
		return errors.Wrap(errors.ErrCodeNotFound, "ClusterPolicy not found", err)
	}
	state, found, err := unstructured.NestedString(cp.Object, "status", "state")
	if err != nil || !found {
		return errors.New(errors.ErrCodeInternal, "ClusterPolicy status.state not found")
	}
	if state != clusterPolicyStateReady {
		return errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("ClusterPolicy state=%s (want ready)", state))
	}

	// 3. DCGM exporter DaemonSet running
	if err := verifyDaemonSetReady(ctx, namespace, "nvidia-dcgm-exporter"); err != nil {
		return errors.Wrap(errors.ErrCodeNotFound, "DCGM exporter check failed", err)
	}

	return nil
}
