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

package inventory

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	k8sclient "aicr.run/pkg/k8s/client"
	"aicr.run/pkg/k8s/labels"
)

const (
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"

	// crdOwnersSubject is what a failed or canceled read was reading.
	crdOwnersSubject = "the Helm release that owns each CRD"
)

var (
	crdResource = schema.GroupVersionResource{
		Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions",
	}
	crdKind = ResourceKind{Group: crdResource.Group, Kind: "CustomResourceDefinition"}
)

// CRDOwner is a CustomResourceDefinition and the Helm release a bundle
// installs it from.
type CRDOwner struct {
	// Name is the CRD's metadata.name.
	Name string

	// Component is the component whose manifests carry the CRD.
	Component string

	// Release and Namespace are the Helm release name and the namespace it
	// installs into, which Helm compares with the CRD's
	// meta.helm.sh/release-name and meta.helm.sh/release-namespace.
	Release   string
	Namespace string
}

// ManifestCRDs is the CRDs one component's manifest files install.
type ManifestCRDs struct {
	Component string

	// Namespace is the namespace the component's releases install into.
	Namespace string

	// WithChart reports the component also installing an upstream chart
	// from a repository. A bundle then carries Post in an injected release of
	// its own, and in the component's one release otherwise.
	WithChart bool

	// ChartOnly reports a component that names a chart and no repository.
	// The Flux deployer alone treats it as WithChart.
	ChartOnly bool

	// Pre and Post are the CRD names in the component's preManifestFiles
	// and manifestFiles.
	Pre  []string
	Post []string
}

// CRDOwners returns the Helm release d installs each CRD in comps from, in
// the order given with Pre ahead of Post. ok is false when d writes no Helm
// release, since nothing then reads a CRD's ownership metadata.
func CRDOwners(d Deployer, comps []ManifestCRDs) (owners []CRDOwner, ok bool) {
	if _, ok = HelmReleaseName(d, "", ""); !ok {
		return nil, false
	}
	for _, c := range comps {
		post := c.Component
		if c.WithChart || (c.ChartOnly && d == DeployerFlux) {
			post += nameSeparator + folderPhasePost
		}
		for _, phase := range []struct {
			folder string
			crds   []string
		}{{c.Component + nameSeparator + folderPhasePre, c.Pre}, {post, c.Post}} {
			release, _ := HelmReleaseName(d, phase.folder, c.Namespace)
			for _, name := range phase.crds {
				owners = append(owners, CRDOwner{Name: name, Component: c.Component, Release: release, Namespace: c.Namespace})
			}
		}
	}

	return owners, true
}

// CRDOwnersOptions is one read of the cluster's CRD owners.
type CRDOwnersOptions struct {
	// Kubeconfig is the path to read the cluster from. Empty uses the ambient
	// resolution pkg/k8s/client applies.
	Kubeconfig string

	// Owners is what to look for. An empty list contacts no cluster.
	Owners []CRDOwner
}

// CRDOwnersResult is what the read looked at and what it found.
type CRDOwnersResult struct {
	// Installed is how many of the requested owners name a CRD the cluster
	// holds, which separates "checked and clean" from "none of them is
	// installed here".
	Installed int

	// Findings is one entry per requested owner whose CRD something else
	// holds, in request order.
	Findings []CRDOwnerMismatch
}

// CRDOwnerMismatch is an installed CRD whose ownership metadata does not
// name the release the bundle installs it from.
type CRDOwnerMismatch struct {
	CRDOwner

	// LiveRelease and LiveNamespace are the release the CRD's metadata names.
	// Both are empty when the CRD lacks the app.kubernetes.io/managed-by=Helm
	// label, without which Helm adopts nothing whatever the annotations say.
	LiveRelease   string
	LiveNamespace string
}

// ScanCRDOwners reports the installed CRDs that carry other ownership
// metadata than the release opts names for them. Installing such a release
// fails Helm's ownership check on each one unless the deployer has Helm take
// ownership. A CRD the cluster does not hold is not a finding.
func ScanCRDOwners(ctx context.Context, opts CRDOwnersOptions) (CRDOwnersResult, error) {
	if len(opts.Owners) == 0 {
		return CRDOwnersResult{}, nil
	}
	if err := validateCRDOwners(opts.Owners); err != nil {
		return CRDOwnersResult{}, err
	}

	_, restConfig, err := k8sclient.GetKubeClientWithConfig(opts.Kubeconfig)
	if err != nil {
		return CRDOwnersResult{}, err
	}
	metaClient, err := k8sclient.NewMetadataClientForConfig(restConfig)
	if err != nil {
		return CRDOwnersResult{}, err
	}

	return scanCRDOwners(ctx, metaClient, opts.Owners)
}

// scanCRDOwners is ScanCRDOwners with the client supplied.
func scanCRDOwners(ctx context.Context, client metadata.Interface, owners []CRDOwner) (CRDOwnersResult, error) {
	if len(owners) == 0 {
		return CRDOwnersResult{}, nil
	}
	if err := validateCRDOwners(owners); err != nil {
		return CRDOwnersResult{}, err
	}

	wanted := make(map[string]struct{}, len(owners))
	for _, owner := range owners {
		wanted[owner.Name] = struct{}{}
	}
	// A list's pages come from one snapshot. When the apiserver expires it
	// part way, the 410's token leads into a later one, and the two together
	// can miss a CRD or show one under an owner it no longer has, so the list
	// starts over instead.
	var live map[string]*metav1.PartialObjectMetadata
	for restarts := 0; ; restarts++ {
		var err error
		live, err = listCRDs(ctx, client, wanted)
		if err == nil {
			break
		}
		if !stderrors.Is(err, errSnapshotExpired) {
			return CRDOwnersResult{}, err
		}
		if restarts == defaults.CRDOwnersListRestarts {
			return CRDOwnersResult{}, errors.WrapWithContext(errors.ErrCodeUnavailable,
				fmt.Sprintf("the apiserver expired the snapshot of the %s list %d times in a row before its "+
					"last page, so no consistent list could be read", kindDescription(crdKind), restarts+1),
				err, map[string]any{ctxKeyResource: crdResource.Resource})
		}
		slog.Debug("CRD list snapshot expired, reading it again from the first page",
			"restart", restarts+1, "limit", defaults.CRDOwnersListRestarts)
	}

	var out CRDOwnersResult
	for _, owner := range owners {
		crd, installed := live[owner.Name]
		if !installed {
			continue
		}
		out.Installed++
		release, namespace := helmOwner(crd)
		if release == owner.Release && namespace == owner.Namespace {
			continue
		}
		out.Findings = append(out.Findings, CRDOwnerMismatch{
			CRDOwner: owner, LiveRelease: release, LiveNamespace: namespace,
		})
	}

	return out, nil
}

// listCRDs reads the cluster's CRDs named in wanted from one snapshot of the
// list. One list rather than a Get per name: a bundle names tens of CRDs and
// a cluster holds a few hundred, metadata only. An error wraps
// errSnapshotExpired when the apiserver expires the snapshot before the last
// page.
func listCRDs(ctx context.Context, client metadata.Interface,
	wanted map[string]struct{}) (map[string]*metav1.PartialObjectMetadata, error) {

	live := make(map[string]*metav1.PartialObjectMetadata, len(wanted))
	opts := metav1.ListOptions{Limit: defaults.AtRiskListPageSize}
	for {
		if err := ctxErr(ctx, crdOwnersSubject); err != nil {
			return nil, err
		}
		page, served, err := listPage(ctx, client, crdOwnersSubject, crdKind, crdResource, &opts,
			defaults.AtRiskStepTimeout, false)
		if err != nil {
			return nil, err
		}
		if !served {
			// Every apiserver serves CRDs, so this is an endpoint that is not
			// one, and reading it as "none installed" would report a clean
			// check that never happened.
			return nil, errors.NewWithContext(errors.ErrCodeUnavailable,
				"the cluster does not serve "+kindDescription(crdKind)+", so nothing could be read about "+
					crdOwnersSubject,
				map[string]any{ctxKeyResource: crdResource.Resource})
		}
		for i := range page.Items {
			if _, ok := wanted[page.Items[i].GetName()]; ok {
				live[page.Items[i].GetName()] = &page.Items[i]
			}
		}
		if page.GetContinue() == "" {
			return live, nil
		}
		if err := advance(&opts, page.GetContinue(), crdResource.Resource); err != nil {
			return nil, err
		}
	}
}

// helmOwner returns the release and namespace item's metadata hands it to,
// or two empty strings when Helm would not read them.
func helmOwner(item metav1.Object) (release, namespace string) {
	if item.GetLabels()[labels.ManagedBy] != helmManagedByValue {
		return "", ""
	}
	annotations := item.GetAnnotations()

	return annotations[helmReleaseNameAnnotation], annotations[helmReleaseNamespaceAnnotation]
}

// validateCRDOwners rejects an owner that could match a CRD carrying no
// ownership metadata at all.
func validateCRDOwners(owners []CRDOwner) error {
	for _, owner := range owners {
		if owner.Name == "" || owner.Release == "" || owner.Namespace == "" {
			return errors.NewWithContext(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %s installs CRD %q from release %q in namespace %q, and all three "+
					"are needed to compare it with the cluster", owner.Component, owner.Name, owner.Release,
					owner.Namespace),
				map[string]any{"crd": owner.Name, "component": owner.Component})
		}
	}

	return nil
}
