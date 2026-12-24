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

package v1

import (
	"fmt"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// ValidationInputVersion is the version of the ValidationInput this build
// writes and reads. The caller stamps it on the input it gives the validator
// Jobs, and validators.Run reports it on the result-contract stamp as
// ctrf.ExtraKeyInputVersion. Bump it when the input gains a field a check
// derives its expectations from:
//   - 1: the input carries its version. No check reads a catalog-derived
//     field yet.
//   - 2: the input carries CatalogInputs: the selected catalog's
//     kubeflow-trainer pin, and what expected-resources derives from
//     component values and manifests.
//   - 3: CatalogInputs also carries the secondary networks the recipe
//     ships, for secondary-network-attachment.
//   - 4: componentRefs carry the registry's inference gateway declaration
//     (InferenceGatewayInputVersion).
//   - 5: CatalogInputs also carries the resolved scale scenarios, each with
//     the digest of its definition, for the scale phase's per-scenario Jobs.
const ValidationInputVersion = 5

// InferenceGatewayInputVersion is the first ValidationInputVersion whose
// componentRefs carry recipe.InferenceGatewayConfig. An input from an earlier
// caller names its gateway only by component, so
// ResolveInputInferenceGatewayProfile reads agentgateway by name for it.
const InferenceGatewayInputVersion = 4

// catalogInputVersions maps a check to the first ValidationInputVersion whose
// input carries everything the check derives from the recipe catalog. A check
// listed here that reads CatalogInputs no longer reads the catalog built into
// its image; the inference checks read the componentRefs' declarations and,
// without one, fall back to agentgateway by name. An image of a check that
// reads CatalogInputs and predates that version still reads the catalog built
// into it, so with a layered or standalone catalog its verdict describes the
// wrong files. An inference image that predates that version can resolve a
// different gateway under any catalog (OlderImageResolvesAnotherInferenceGateway).
// A result that reports no version may come from such an image, or from logs
// that could not be read; either way the caller cannot tell which catalog the
// verdict describes.
var catalogInputVersions = map[string]int{
	// CatalogInputs.KubeflowTrainerVersion, for the Trainer self-install.
	"nccl-all-reduce-bw":      2,
	"nccl-all-reduce-bw-net":  2,
	"nccl-all-reduce-bw-nvls": 2,
	// CatalogInputs.Components: value-gated health checks, Nodewright CR
	// names, and RDMA fabric resources.
	ExpectedResourcesCheckName: 2,
	// CatalogInputs.SecondaryNetworks.
	SecondaryNetworkAttachmentCheckName: 3,
	// The inference gateway declaration on componentRefs, which a --data
	// registry can give a component the embedded one does not declare;
	// inference-perf reads it only in gateway-epp routing mode.
	InferenceGatewayCheckName: InferenceGatewayInputVersion,
	InferencePerfCheckName:    InferenceGatewayInputVersion,
}

// CatalogInputs holds what the caller derives from the selected recipe
// catalog for the checks listed in CatalogInputVersion that read it, all but
// the inference checks. A check reads these values and never the catalog
// built into its image, so a layered or standalone catalog decides what the
// check expects.
type CatalogInputs struct {
	// KubeflowTrainerVersion is the catalog's kubeflow-trainer chart pin,
	// the last source for the release the NCCL checks self-install. Empty
	// when the catalog pins none.
	KubeflowTrainerVersion string `json:"kubeflowTrainerVersion,omitempty" yaml:"kubeflowTrainerVersion,omitempty"`

	// Components maps a component name to what the caller derived from that
	// component's values and manifests for the expected-resources check. It
	// has an entry for each enabled component the check derives from, and
	// is empty when that check is not going to run.
	Components map[string]ComponentInputs `json:"components,omitempty" yaml:"components,omitempty"`

	// SecondaryNetworks is what the recipe ships for secondary networks,
	// for the secondary-network-attachment check. Nil when that check is
	// not going to run; empty when the recipe ships none.
	SecondaryNetworks *SecondaryNetworks `json:"secondaryNetworks,omitempty" yaml:"secondaryNetworks,omitempty"`

	// ScaleScenarios carries the scale scenarios the caller selected and
	// resolved, one per Job the scale phase runs (see ScaleScenarioInput).
	// Empty for every run that is not a scale run: the phase is
	// explicit-only, and no other phase reads these.
	ScaleScenarios []ScaleScenarioInput `json:"scaleScenarios,omitempty" yaml:"scaleScenarios,omitempty"`
}

// SecondaryNetworks is what the caller derived about the recipe's secondary
// networks by rendering every enabled component's manifests with its
// effective values.
type SecondaryNetworks struct {
	// Networks lists every NetworkAttachmentDefinition the recipe ships,
	// directly or as the NAD the SR-IOV Network Operator renders from a
	// SriovNetwork or SriovIBNetwork, sorted by namespace and name.
	Networks []SecondaryNetwork `json:"networks,omitempty" yaml:"networks,omitempty"`

	// PoolSubnets maps each nv-ipam IPPool the recipe ships to its subnet in
	// CIDR form.
	PoolSubnets map[string]string `json:"poolSubnets,omitempty" yaml:"poolSubnets,omitempty"`
}

// The ways a secondary network reaches the cluster, for SecondaryNetwork.Kind:
// as the NAD the SR-IOV Network Operator renders from a SriovNetwork or
// SriovIBNetwork, or as a NetworkAttachmentDefinition the recipe ships as-is.
const (
	SecondaryNetworkKindSRIOV = "sriov"
	SecondaryNetworkKindNAD   = "nad"
)

// SecondaryNetwork is one NetworkAttachmentDefinition the recipe ships.
type SecondaryNetwork struct {
	// Namespace and Name locate the NAD a pod annotation references.
	Namespace string `json:"namespace" yaml:"namespace"`
	Name      string `json:"name" yaml:"name"`

	// Resource is the extended resource a pod requests to get the
	// network's device, or empty when the NAD names none.
	Resource string `json:"resource,omitempty" yaml:"resource,omitempty"`

	// Kind is SecondaryNetworkKindSRIOV or SecondaryNetworkKindNAD.
	Kind string `json:"kind" yaml:"kind"`

	// Source names the manifest object and component that declared it.
	Source string `json:"source,omitempty" yaml:"source,omitempty"`

	// RequiresPCI reports that the network attaches an SR-IOV VF, so its
	// network-status entry must carry the VF's PCI address.
	RequiresPCI bool `json:"requiresPCI,omitempty" yaml:"requiresPCI,omitempty"`

	// IPAMDeclared reports that the network's CNI config assigns an
	// address.
	IPAMDeclared bool `json:"ipamDeclared,omitempty" yaml:"ipamDeclared,omitempty"`

	// IPAMPools are the nv-ipam pool names the IPAM block allocates from.
	IPAMPools []string `json:"ipamPools,omitempty" yaml:"ipamPools,omitempty"`

	// IPAMSubnets are the address ranges, in CIDR form, the IPAM block
	// declares inline.
	IPAMSubnets []string `json:"ipamSubnets,omitempty" yaml:"ipamSubnets,omitempty"`

	// IPAMUnverified names the IPAM types whose address range is not read,
	// so the addresses they assign are not bounded.
	IPAMUnverified []string `json:"ipamUnverified,omitempty" yaml:"ipamUnverified,omitempty"`
}

// ComponentInputs is what the caller derived for one component by rendering
// its manifests with its effective values. Which fields apply depends on the
// component.
type ComponentInputs struct {
	// RendersNoObjects reports that the component's manifests render no
	// Kubernetes object, as for a component its values gate off. Its
	// registry health check is then not asserted. Set for
	// gcp-driver-installer and dra-node-labeler.
	RendersNoObjects bool `json:"rendersNoObjects,omitempty" yaml:"rendersNoObjects,omitempty"`

	// NodewrightCRNames lists the Nodewright CRs the component's manifests
	// render, which the check verifies by name. Empty when the values
	// suppress every CR. Set for nodewright-customizations.
	NodewrightCRNames []string `json:"nodewrightCRNames,omitempty" yaml:"nodewrightCRNames,omitempty"`

	// RDMAFabricResources lists the extended resources the recipe's RDMA
	// fabric advertises, which the check waits for on the Mellanox cohort.
	// Set for a network-operator that DeclaresRDMAFabric.
	RDMAFabricResources []string `json:"rdmaFabricResources,omitempty" yaml:"rdmaFabricResources,omitempty"`
}

// The catalog names of the deployment checks that read
// CatalogInputs.Components and CatalogInputs.SecondaryNetworks.
const (
	ExpectedResourcesCheckName          = "expected-resources"
	SecondaryNetworkAttachmentCheckName = "secondary-network-attachment"
)

// NICClusterPolicyManifestMarker identifies a NicClusterPolicy manifest
// (nic-cluster-policy-aks.yaml, nic-cluster-policy-oke-{gb200,l40s}.yaml
// under recipes/components/network-operator/manifests/) among a
// network-operator ComponentRef's ManifestFiles. OCP wires a different
// component (network-operator-ocp) and manifest name and so does not match;
// kind and talos enable network-operator without this manifest.
const NICClusterPolicyManifestMarker = "nic-cluster-policy"

// DeclaresRDMAFabric reports whether a network-operator ComponentRef stands
// up an RDMA fabric: it declares a NicClusterPolicy manifest that Helm
// deploys (DeploysObjects), which creates an RDMA device plugin. A GPU node
// that does not yet advertise the fabric resource is then still converging,
// not without a fabric.
//
// pkg/bundler/readiness.go's recipeAttachesNicClusterPolicy asks the same
// question for the bundler's readiness gate, by scanning manifest content
// across every ComponentRef. Keep the two in step when an overlay changes
// how a NicClusterPolicy is attached.
func DeclaresRDMAFabric(ref recipe.ComponentRef) bool {
	for _, f := range ref.ManifestFiles {
		if DeploysObjects(f) && strings.Contains(f, NICClusterPolicyManifestMarker) {
			return true
		}
	}
	return false
}

// helmNotesSuffix ends a chart's notes file, which Helm prints after an
// install and never deploys.
const helmNotesSuffix = "NOTES.txt"

// DeploysObjects reports whether Helm deploys objects from the manifest at
// manifestPath. A bundle places each manifest in a chart's templates/, and
// Helm renders every template but deploys neither its notes (a file ending in
// NOTES.txt) nor its partials (a base name starting with "_"). A manifest it
// does not deploy declares nothing a check should expect.
func DeploysObjects(manifestPath string) bool {
	base := manifestPath[strings.LastIndex(manifestPath, "/")+1:]
	return !strings.HasPrefix(base, "_") && !strings.HasSuffix(base, helmNotesSuffix)
}

// RequireCatalogInputs returns vi's catalog-derived inputs for a check that
// needs ValidationInputVersion version.
//
// Errors:
//   - ErrCodeInvalidRequest when the caller wrote an older input version, or
//     none, or the input carries no catalog inputs, as when a caller writes
//     the input without deriving them. The check must fail then, and must
//     not fall back to the catalog built into its image.
func RequireCatalogInputs(vi *ValidationInput, version int) (*CatalogInputs, error) {
	written := 0
	if vi != nil {
		written = vi.InputVersion
	}
	if vi == nil || written < version {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the validation input has version %d and this check needs version %d, which carries what the caller derives "+
				"from the recipe catalog: run it with an aicr release that matches this validator image", written, version))
	}
	if vi.Catalog == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"the validation input carries nothing derived from the recipe catalog, which this check needs: "+
				"the caller must derive it before the Jobs run (validator.DeriveCatalogInputs)")
	}
	return vi.Catalog, nil
}

// SetCatalogInputVersionForTesting lists check as deriving its expectations
// from ValidationInputVersion version, and returns a function that restores
// the previous state.
func SetCatalogInputVersionForTesting(check string, version int) (restore func()) {
	previous, listed := catalogInputVersions[check]
	catalogInputVersions[check] = version
	return func() {
		if listed {
			catalogInputVersions[check] = previous
		} else {
			delete(catalogInputVersions, check)
		}
	}
}

// CatalogInputVersion returns the first ValidationInputVersion that carries
// the catalog-derived input of the named check, and false for a check that
// derives nothing from the recipe catalog.
func CatalogInputVersion(check string) (int, bool) {
	version, ok := catalogInputVersions[check]
	return version, ok
}
