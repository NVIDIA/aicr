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

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"aicr.run/pkg/defaults"
)

// A sweep deletes the gvr objects in namespace that match selects. An empty
// namespace covers the whole cluster.
type sweep struct {
	gvr       schema.GroupVersionResource
	namespace string
	match     func(metav1.Object) bool
}

var (
	clusterRoleBindingGVR = rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings")
	clusterRoleGVR        = rbacv1.SchemeGroupVersion.WithResource("clusterroles")
	roleBindingGVR        = rbacv1.SchemeGroupVersion.WithResource("rolebindings")
	roleGVR               = rbacv1.SchemeGroupVersion.WithResource("roles")
	jobGVR                = batchv1.SchemeGroupVersion.WithResource("jobs")
	configMapGVR          = corev1.SchemeGroupVersion.WithResource("configmaps")
	serviceAccountGVR     = corev1.SchemeGroupVersion.WithResource("serviceaccounts")
)

var artifactSweeps = []sweep{
	{gvr: clusterRoleBindingGVR, match: isAICRClusterRBAC},
	{gvr: clusterRoleGVR, match: isAICRClusterRBAC},
	{gvr: jobGVR, namespace: defaults.GPUOperatorNamespace, match: isSnapshotAgentObject},
	{gvr: serviceAccountGVR, namespace: defaults.GPUOperatorNamespace, match: isSnapshotAgentObject},
	{gvr: roleGVR, namespace: defaults.GPUOperatorNamespace, match: isSnapshotAgentObject},
	{gvr: roleBindingGVR, namespace: defaults.GPUOperatorNamespace, match: isSnapshotAgentObject},
}

// validationRunSweeps reclaim aicr validate leftovers when
// defaults.ValidationNamespace itself is kept.
var validationRunSweeps = []sweep{
	{gvr: jobGVR, namespace: defaults.ValidationNamespace, match: isValidationRunObject},
	{gvr: configMapGVR, namespace: defaults.ValidationNamespace, match: isValidationRunObject},
	{gvr: jobGVR, namespace: defaults.ValidationNamespace, match: isSnapshotAgentRunObject},
	{gvr: serviceAccountGVR, namespace: defaults.ValidationNamespace, match: isSnapshotAgentRunObject},
	{gvr: roleGVR, namespace: defaults.ValidationNamespace, match: isSnapshotAgentRunObject},
	{gvr: roleBindingGVR, namespace: defaults.ValidationNamespace, match: isSnapshotAgentRunObject},
}

// removeValidatorArtifacts returns the namespace it deleted, or nil when it
// kept defaults.ValidationNamespace or ran under --dry-run. It keeps the
// namespace when it holds one of failedReleases, namespace/name releases whose
// uninstall failed and that may still be installed, or one of c.held, since
// deleting it deletes their records, and when a failed read may have hidden
// one. It also keeps it when webhooks reports a kept CRD whose conversion
// webhook is gone, since deleting it would hang, when it serves a kept CRD's
// live one, or when the webhooks could not be checked. Its sweeps never match
// a release's Secret.
func (c *cleaner) removeValidatorArtifacts(ctx context.Context, failedReleases []string, webhooks webhookCheck) []string {
	c.log.Info("phase 2: removing AICR validator and snapshot-agent artifacts")
	for _, s := range artifactSweeps {
		if ctx.Err() != nil {
			return nil
		}
		c.runSweep(ctx, s)
	}
	failedHere := releasesIn(failedReleases, defaults.ValidationNamespace)
	heldHere := releasesIn(c.held, defaults.ValidationNamespace)
	servingHere := webhooks.serving[defaults.ValidationNamespace]
	switch {
	case c.excludedNS(defaults.ValidationNamespace):
		c.log.Info("skipping excluded namespace", "namespace", defaults.ValidationNamespace)
	case c.opts.keepNamespaces || len(failedHere) > 0 || len(heldHere) > 0 || webhooks.dead || webhooks.err != nil ||
		len(servingHere) > 0 || c.holdReadFailed:
		switch {
		case len(failedHere) > 0:
			c.log.Warn("keeping namespace that holds helm releases whose uninstall failed, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace, "releases", failedHere)
		case c.opts.keepNamespaces:
			c.log.Info("skipping namespace deletion, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace, "flag", "--keep-namespaces")
		case webhooks.dead:
			c.log.Warn("keeping namespace, since a kept CRD converts through a webhook whose Service is gone, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace)
		case webhooks.err != nil:
			c.log.Warn("keeping namespace, since the conversion webhooks of kept CRDs could not be checked, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace)
		case len(servingHere) > 0:
			c.log.Warn("keeping namespace that serves a kept CRD's conversion webhook, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace, "crds", servingHere)
		case c.holdReadFailed:
			c.log.Warn("keeping namespace, since a failed helm release read may have hidden a release cleanup must hold in it, "+
				"removing its aicr validate objects", "namespace", defaults.ValidationNamespace)
		// Last, so the hold counts only when nothing else keeps the namespace,
		// as in phase 4.
		default:
			c.heldKeptNamespace = true
			c.log.Warn("keeping namespace that holds helm releases cleanup holds, removing its aicr validate objects",
				"namespace", defaults.ValidationNamespace, "releases", heldHere)
		}
		for _, s := range validationRunSweeps {
			if ctx.Err() != nil {
				return nil
			}
			c.runSweep(ctx, s)
		}
	default:
		c.deleteNamespace(ctx, defaults.ValidationNamespace)
		if !c.opts.dryRun {
			return []string{defaults.ValidationNamespace}
		}
	}
	return nil
}

// where names the sweep's resource, and its namespace when it has one.
func (s sweep) where() string {
	if s.namespace == "" {
		return s.gvr.Resource
	}
	return s.gvr.Resource + " in " + s.namespace
}

func (c *cleaner) runSweep(ctx context.Context, s sweep) {
	res := c.dyn.Resource(s.gvr).Namespace(s.namespace)
	listCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	list, err := res.List(listCtx, metav1.ListOptions{})
	cancel()
	if err != nil {
		c.log.Warn("could not list objects, skipping", "resource", s.gvr.Resource, "error", err)
		c.skip("validator artifact sweep of "+s.where()+": listing failed", err)
		return
	}
	background := metav1.DeletePropagationBackground
	for i := range list.Items {
		if ctx.Err() != nil {
			return
		}
		obj := &list.Items[i]
		if !s.match(obj) {
			continue
		}
		var delErr error
		deleted := c.deleteObject(ctx, s.gvr.Resource, s.namespace, obj.GetName(), func(ctx context.Context) error {
			delErr = res.Delete(ctx, obj.GetName(), metav1.DeleteOptions{PropagationPolicy: &background})
			return delErr
		})
		if !deleted {
			c.skip("validator artifact sweep of "+s.where()+": deleting "+obj.GetName()+" failed", delErr)
		}
	}
}
