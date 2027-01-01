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

/*
Package flux provides Flux manifest generation for AICR recipes.

The flux package generates Flux custom resources from RecipeResult objects,
enabling GitOps-based deployment of GPU-accelerated infrastructure components
using the Flux toolkit.

# Overview

The package generates:
  - HelmRelease CRs for all components (helm.toolkit.fluxcd.io/v2)
  - HelmRepository source CRs for upstream chart repositories (source.toolkit.fluxcd.io/v1)
  - GitRepository source CRs for local Helm chart sources (source.toolkit.fluxcd.io/v1),
    omitted under an OCI output reference, where local charts are consumed via
    ArtifactGenerator + ExternalArtifact instead
  - Local Helm charts (Chart.yaml + templates/) for manifest-only components
  - A root kustomization.yaml (plain Kustomize) that orchestrates all resources
  - README with deployment instructions

# Deployment Ordering

Components are deployed in order using Flux dependsOn references. The deployment
order is determined by the recipe's DeploymentOrder field. Each component depends
on the component immediately preceding it in the order.

When a component declares pre-manifests (ComponentRef.PreManifestFiles, or
synthesized bundler manifests like the GKE critical-priority ResourceQuota),
the generator emits a <name>-pre HelmRelease ahead of the primary chart and
rewires the primary's dependsOn to point at <name>-pre. The chain becomes:
previous → <name>-pre → <name> → <name>-post → next.

# Manifest Templates

Charts generated from recipe manifests ship their templates unrendered, and
helm-controller renders them when it reconciles the release. The generator
also renders each one once, with the component's bundle-time values, and
discards the output, so that values a template refuses with fail refuse the
bundle. It leaves out a partial, a file named with a leading underscore,
which Helm does not render on its own. No other render error does, and a component with dynamic paths is not
rendered; both are logged. That render uses Sprig's default, as Helm does,
which returns its fallback for false, zero, and an empty list or map, and
reads a missing key as Helm does, so a field read through one fails the
render and the manifest is logged as not checked; a fail reached past such a
read still refuses the bundle.

For a component that ships both an upstream chart and post manifests, a
bundle-time render of those post templates also decides whether a
<name>-post HelmRelease is emitted: when none of them renders an object, the
release is omitted and a successor's dependsOn references the primary release
instead. That probe keeps a post template it cannot render, and the -post
release with it. A manifest-only component keeps its manifests in the primary
chart rather than in a -post release, and a component with dynamic paths
keeps its -post release without being probed.

# Source Deduplication

Multiple components sharing the same upstream repository (e.g., two charts from
the same Helm repo) produce a single HelmRepository source CR.

# OCI Support

OCI-based Helm repositories (prefixed with oci://) generate HelmRepository CRs
with spec.type set to "oci". HTTPS repositories use the default type.

# OCI Bundle Mode (ArtifactGenerator)

When Generator.OCISourceName is set (auto-derived by the CLI when --deployer
flux and --output oci://... are combined), local-chart components emit an
ArtifactGenerator CR (source.extensions.fluxcd.io/v1beta1) that extracts the
chart sub-directory from the outer OCIRepository into an ExternalArtifact. The
HelmRelease then references this ExternalArtifact via spec.chartRef instead of
the traditional spec.chart.spec.sourceRef pointing at a GitRepository.

This eliminates the placeholder GitRepository URL
(https://github.com/YOUR_ORG/YOUR_REPO.git) that is unreachable under OCI
consumption, allowing Flux to fully reconcile all HelmReleases.

**Prerequisites (OCI output only):** Flux v2.7+ with source-watcher controller
deployed (source.extensions.fluxcd.io) and ExternalArtifact=true feature gate
enabled on helm-controller. These are only required when --output targets an
OCI registry. Without both, OCI bundles generate successfully but
HelmReleases will not reconcile at deploy time. Git-based bundles
(--output /path/to/dir) do not use ArtifactGenerator and have no additional
prerequisites.

**Flux version for the hook-to-resource migrations (git and OCI output):** the
one-time patches in the component catalog's network-operator,
gpu-operator-ocp-olm/cert-manager-ocp-olm, network-operator-ocp-olm and
nfd-ocp-olm upgrade notes set spec.upgrade.serverSideApply, which exists from helm-controller
v1.5.0 (Flux v2.8.0); helm-controller v1.4.0 (Flux v2.7) rejects it. The
patches apply only to a release that Flux first installed client-side, when
upgrading from a bundle generated before the change. Without the patch, the
gpu-operator-ocp-olm and cert-manager-ocp-olm upgrade, the
network-operator-ocp-olm upgrade from a bundle newer than v1.4.0, and the
nfd-ocp-olm upgrade of a bundle that pins NFD (openshiftVersion or
subscription.startingCSV) adopt the Subscription without its pin while the HelmRelease reports success. From
v1.4.0 or earlier, the network-operator-ocp-olm upgrade adopts the old
all-namespaces OperatorGroup unchanged, so the approved CSV fails with
UnsupportedOperatorGroup and the Network Operator never runs (see the OpenShift
guide's "Network Operator Subscription Rename"); see the catalog notes "gpu-operator-ocp-olm and cert-manager-ocp-olm:
Subscriptions pinned to a CSV under Manual approval" and
"network-operator-ocp-olm: Subscription pinned to a CSV under Manual
approval" and "nfd-ocp-olm: Subscription pinned per OpenShift release". That
requirement is
separate from the OCI prerequisites above, and the generated HelmReleases
never set the field.

**CLI flags:**
  - --flux-oci-source-name: name of the OCIRepository CR that Flux uses to
    pull the bundle (default: "aicr-bundle"). Must match the OCIRepository
    deployed in the target cluster.
  - --flux-namespace: Kubernetes namespace where Flux CRs are deployed
    (default: "flux-system"). Must match the Flux installation namespace.

# Component Type Support

Only Helm components (type "helm") are currently supported. Kustomize
components produce an ErrCodeInvalidRequest error at generation time.

# Usage

	generator := &flux.Generator{
		RecipeResult:     recipeResult,
		ComponentValues:  componentValues,
		Version:          "v0.9.0",
		RepoURL:          "https://github.com/my-org/my-gitops-repo.git",
		IncludeChecksums: true,
	}

	output, err := generator.Generate(ctx, "/path/to/output")
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("Generated %d files (%d bytes)\n", len(output.Files), output.TotalSize)

# Generated Structure

	output/
	├── kustomization.yaml              # Root Kustomize orchestration
	├── README.md                       # Deployment instructions
	├── checksums.txt                   # SHA256 checksums (optional)
	├── sources/                        # Present only when a source CR is written
	│   ├── gitrepo-<name>.yaml         # GitRepository (for local Helm charts)
	│   ├── helmrepo-charts-jetstack-io.yaml
	│   └── helmrepo-helm-ngc-nvidia-com-nvidia.yaml
	├── cert-manager/
	│   └── helmrelease.yaml            # HelmRelease (HelmRepository source)
	├── gpu-operator-pre/               # Synthesized when PreManifestFiles is non-empty
	│   ├── Chart.yaml                  # Local Helm chart for pre-phase manifest templates
	│   ├── artifactgenerator.yaml      # ArtifactGenerator (OCI mode only)
	│   ├── helmrelease.yaml            # HelmRelease (GitRepository or chartRef ExternalArtifact)
	│   └── templates/
	│       └── gke-critical-pods-quota.yaml  # e.g. synthesized GKE ResourceQuota (issue #915)
	├── gpu-operator/
	│   └── helmrelease.yaml            # HelmRelease (HelmRepository source); dependsOn gpu-operator-pre
	└── nodewright-customizations/
	    ├── Chart.yaml                  # Local Helm chart for manifest templates
	    ├── artifactgenerator.yaml      # ArtifactGenerator (OCI mode only)
	    ├── helmrelease.yaml            # HelmRelease (GitRepository or chartRef ExternalArtifact)
	    └── templates/
	        └── tuning.yaml             # Manifest template rendered by Helm controller
*/
package flux
