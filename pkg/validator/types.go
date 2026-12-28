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

// Package validator provides a container-per-validator execution engine
// for AICR cluster validation. Each validator is an OCI container image
// run as a Kubernetes Job, communicating results via exit codes and
// termination messages.
package validator

import (
	"time"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/ctrf"
)

// Validator orchestrates validation runs using containerized validators.
type Validator struct {
	// Version is the validator version (typically the CLI version).
	Version string

	// Commit is the git commit SHA from the CLI build. Used to resolve
	// dev-build validator images to SHA-tagged images pushed by on-push CI.
	Commit string

	// Kubeconfig is an optional, run-scoped path overriding the Kubernetes
	// client configuration used for validation namespace, RBAC, ConfigMap, Job,
	// and result operations. Empty uses the shared default client.
	Kubeconfig string

	// Namespace is the Kubernetes namespace for validation Jobs.
	Namespace string

	// RunID is a unique identifier for this validation run.
	RunID string

	// Cleanup controls whether to delete Jobs, ConfigMaps, and RBAC after validation.
	Cleanup bool

	// ServiceAccountName, when non-empty, names an existing ServiceAccount in
	// Namespace that validator Jobs run as verbatim. The run then creates and
	// deletes no ServiceAccount or ClusterRoleBinding and does not apply the
	// namespace: an administrator provisions all three, binding the
	// ServiceAccount to cluster-admin, and the run verifies that binding
	// before deploying anything. Empty (the default) creates a per-run
	// ServiceAccount bound to cluster-admin and deletes both at cleanup.
	ServiceAccountName string

	// ImagePullSecrets are secret names for pulling validator images.
	ImagePullSecrets []string

	// NoCluster controls whether to skip cluster operations (dry-run mode).
	NoCluster bool

	// Tolerations are passed to validation workloads (e.g., NCCL benchmark pods)
	// to override their default scheduling constraints. Does not affect the
	// orchestrator Job itself.
	Tolerations []corev1.Toleration

	// NodeSelector is passed to validation workloads (e.g., NCCL benchmark pods)
	// to override platform-specific node selectors. Use when GPU nodes have
	// non-standard labels. Does not affect the orchestrator Job itself.
	NodeSelector map[string]string

	// ImageRegistryOverride, when non-empty, replaces the registry prefix
	// of all validator container images. Forwarded to the validator Job's
	// container env as AICR_VALIDATOR_IMAGE_REGISTRY so inner workloads
	// (e.g., AIPerf benchmark images) resolve from the same registry.
	ImageRegistryOverride string

	// ImageTagOverride, when non-empty, overrides the resolved image tag
	// of all validator container images. Forwarded to the validator Job's
	// container env as AICR_VALIDATOR_IMAGE_TAG. Intended for feature-branch
	// dev builds whose commit SHA has no published image; typical value: "latest".
	ImageTagOverride string

	// FailFast, when true, stops validation after the first phase that reports
	// StatusFailed. By default (false) all phases run and produce results.
	FailFast bool

	// SkipChecks names checks the caller has declared out of scope for this
	// run: they are withheld from every requested phase and recorded in that
	// phase's report as skipped. Empty (the default) runs every check the
	// validation declares. See skip_checks.go for what this is for, why it is
	// a skip list rather than an allow list, and the two guards that keep it
	// from turning a red run green.
	SkipChecks []string

	// ScaleEnvironment is the one-line name of the cluster a scale run is
	// measured on, recorded verbatim after trimming as the CTRF report's
	// testEnvironment. A live scale run requires it (ADR-033): a scale claim
	// is about a particular cluster, and a result that does not say which is
	// not evidence of anything. Empty, the default, is what every run that is
	// not a scale run carries, and what a --no-cluster scale run may carry.
	ScaleEnvironment string

	// ScaleRunnerNodeSelector constrains where the scale runner pod itself
	// runs, as a hard requirement. It never reaches the generated load, and
	// never any other phase. Empty, the default, schedules the runner the way
	// every other orchestrator pod is scheduled.
	ScaleRunnerNodeSelector map[string]string

	// dataProvider supplies the recipe data files used to load the validator
	// catalog. When nil, catalog.Load falls back to the package-global provider.
	dataProvider recipe.DataProvider

	// bundleDir is the bundle that deployed the recipe (WithBundle). Empty
	// derives secondary networks without one.
	bundleDir string

	// kubeClientFactory is an internal test seam for explicit-path client
	// creation. Production validators leave it nil and use BuildKubeClient.
	kubeClientFactory kubeClientFactory
}

// PhaseResult is the outcome of running all validators in a single phase.
type PhaseResult struct {
	// Phase is the phase that was executed.
	Phase Phase

	// Status is the overall phase status derived from the CTRF summary.
	Status string

	// Report is the CTRF report for this phase.
	Report *ctrf.Report

	// Duration is the wall-clock time for the entire phase.
	Duration time.Duration
}
