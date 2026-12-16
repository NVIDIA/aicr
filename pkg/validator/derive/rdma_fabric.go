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

package derive

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

// Resource prefixes applied when a manifest does not carry one:
//   - k8s-rdma-shared-dev-plugin defaults to "rdma"
//     (github.com/Mellanox/k8s-rdma-shared-dev-plugin, rdmaHcaResourcePrefix).
//   - sriov-network-device-plugin inside a NicClusterPolicy defaults to
//     "intel.com" (github.com/k8snetworkplumbingwg/sriov-network-device-plugin,
//     resourcePrefix).
//   - SriovNetworkNodePolicy resources are prefixed by the SR-IOV Network
//     Operator, which the network-operator chart sets to "nvidia.com" unless
//     the component's values override
//     sriov-network-operator.operator.resourcePrefix (sriovResourcePrefix);
//     the policy itself carries only resourceName.
const (
	rdmaSharedDefaultResourcePrefix = "rdma"
	sriovDefaultResourcePrefix      = "intel.com"
	SriovOperatorResourcePrefix     = "nvidia.com"
)

// sriovNodePolicyManifestMarker is the filename substring that marks a
// manifest carrying SriovNetworkNodePolicy documents.
const sriovNodePolicyManifestMarker = "sriov"

// nicClusterPolicyDoc is the minimal NicClusterPolicy shape the fabric gate
// needs: which device-plugin block(s) the policy deploys and their embedded
// plugin config. Both configs arrive as JSON strings, verbatim from the
// plugin's own config-file format.
type nicClusterPolicyDoc struct {
	Kind string `json:"kind"`
	Spec struct {
		RdmaSharedDevicePlugin *nicDevicePluginSpec `json:"rdmaSharedDevicePlugin"`
		SriovDevicePlugin      *nicDevicePluginSpec `json:"sriovDevicePlugin"`
	} `json:"spec"`
}

type nicDevicePluginSpec struct {
	Config string `json:"config"`
}

// nicResourceEntry is the shared shape of one resource declaration inside
// either plugin's JSON config.
type nicResourceEntry struct {
	ResourcePrefix string `json:"resourcePrefix"`
	ResourceName   string `json:"resourceName"`
}

// sriovNetworkNodePolicyDoc is the minimal SriovNetworkNodePolicy shape the
// fabric gate needs: the resource the SR-IOV Network Operator's device plugin
// advertises for the VFs the policy creates.
type sriovNetworkNodePolicyDoc struct {
	Kind string `json:"kind"`
	Spec struct {
		ResourceName string `json:"resourceName"`
	} `json:"spec"`
}

// RDMAFabricResources derives the extended-resource names the recipe's fabric
// actually advertises, by rendering the relevant manifests with each
// component's effective values and reading the resource declarations: the
// device-plugin config in ncpRef's NicClusterPolicy, plus every
// SriovNetworkNodePolicy any component in refs attaches.
//
// Deriving the resources from the manifests — instead of hardcoding a
// per-provider constant — keeps verifyRDMAFabricReady polling for exactly what
// the recipe's own fabric will publish, so a new provider or an edited
// resourceName can never reintroduce the poll-forever mismatch (#2356 review).
// TestRDMAFabricResources_RealManifests pins the AKS manifest's parse to
// helper.AKSRdmaSharedResource so this parser and the NCCL consumer's constant
// cannot drift.
//
// Fail-closed contract: any read, render, or parse failure is an error, and so
// is a marker-matched manifest set that declares no resource at all. "Could not
// derive the fabric resource" must never degrade into "skip the fabric gate".
// The result is sorted and de-duplicated; the gate polls each entry.
func RDMAFabricResources(goCtx context.Context, dp recipe.DataProvider, ncpRef recipe.ComponentRef, refs []recipe.ComponentRef) ([]string, error) {
	resources := map[string]struct{}{}

	for _, path := range ncpRef.ManifestFiles {
		if !v1.DeploysObjects(path) || !strings.Contains(path, v1.NICClusterPolicyManifestMarker) {
			continue
		}
		rendered, err := RenderComponentManifest(goCtx, dp, ncpRef, path, "NicClusterPolicy")
		if err != nil {
			return nil, err
		}
		found, perr := nicClusterPolicyResources(rendered)
		if perr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to parse NicClusterPolicy manifest %s for component %s", path, ncpRef.Name), perr)
		}
		for _, r := range found {
			resources[r] = struct{}{}
		}
	}

	// prefix is the SR-IOV operator's resource prefix, resolved once, when a
	// policy manifest is first found.
	var prefix string
	for _, ref := range refs {
		for _, path := range ref.ManifestFiles {
			if !v1.DeploysObjects(path) || !strings.Contains(path, sriovNodePolicyManifestMarker) {
				continue
			}
			rendered, err := RenderComponentManifest(goCtx, dp, ref, path, "SriovNetworkNodePolicy")
			if err != nil {
				return nil, err
			}
			if prefix == "" {
				if prefix, err = sriovResourcePrefix(goCtx, dp, ncpRef); err != nil {
					return nil, err
				}
			}
			found, perr := sriovNodePolicyResources(rendered, prefix)
			if perr != nil {
				return nil, errors.Wrap(errors.ErrCodeInternal,
					fmt.Sprintf("failed to parse SriovNetworkNodePolicy manifest %s for component %s", path, ref.Name), perr)
			}
			for _, r := range found {
				resources[r] = struct{}{}
			}
		}
	}

	if len(resources) == 0 {
		return nil, errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("component %s declares a NicClusterPolicy manifest but no device-plugin "+
				"resource could be derived from it or from any SriovNetworkNodePolicy manifest; "+
				"the RDMA fabric readiness gate cannot run", ncpRef.Name))
	}
	out := make([]string, 0, len(resources))
	for r := range resources {
		out = append(out, r)
	}
	sort.Strings(out)
	return out, nil
}

// RenderComponentManifest loads one of ref's manifest files from dp (nil
// reads the embedded catalog) and renders it with the component's effective
// values. kind names the expected document in error messages only.
func RenderComponentManifest(goCtx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef, path, kind string) ([]byte, error) {
	select {
	case <-goCtx.Done():
		return nil, errors.WrapCtxErr(goCtx.Err(), errors.ErrCodeTimeout,
			fmt.Sprintf("interrupted while rendering %s manifest %s", kind, path))
	default:
	}
	values, err := recipe.GetComponentValuesWithContext(goCtx, dp, &ref)
	if err != nil {
		return nil, catalogReadError(goCtx, err,
			fmt.Sprintf("failed to resolve effective values for component %s", ref.Name))
	}
	content, err := recipe.GetManifestContentWithContext(goCtx, dp, path)
	if err != nil {
		return nil, catalogReadError(goCtx, err,
			fmt.Sprintf("failed to load %s manifest %s for component %s", kind, path, ref.Name))
	}
	rendered, err := manifest.Render(content, componentRenderInput(ref, values))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to render %s manifest %s for component %s", kind, path, ref.Name), err)
	}
	return rendered, nil
}

// nicClusterPolicyResources extracts every "<prefix>/<name>" extended resource
// declared by the NicClusterPolicy document(s) in rendered manifest content.
// Objects of other kinds are skipped. Content renderedObjects rejects is an
// error, so a malformed policy does not read as no fabric.
func nicClusterPolicyResources(rendered []byte) ([]string, error) {
	objects, err := renderedObjects(rendered)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, object := range objects {
		var ncp nicClusterPolicyDoc
		if err := decodeObject(object, &ncp); err != nil {
			return nil, err
		}
		if ncp.Kind != "NicClusterPolicy" {
			continue
		}
		if p := ncp.Spec.RdmaSharedDevicePlugin; p != nil {
			var cfg struct {
				ConfigList []nicResourceEntry `json:"configList"`
			}
			if err := json.Unmarshal([]byte(p.Config), &cfg); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInternal,
					"failed to decode rdmaSharedDevicePlugin config JSON", err)
			}
			for _, e := range cfg.ConfigList {
				r, rerr := qualifiedNICResource(e, rdmaSharedDefaultResourcePrefix)
				if rerr != nil {
					return nil, rerr
				}
				out = append(out, r)
			}
		}
		if p := ncp.Spec.SriovDevicePlugin; p != nil {
			var cfg struct {
				ResourceList []nicResourceEntry `json:"resourceList"`
			}
			if err := json.Unmarshal([]byte(p.Config), &cfg); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInternal,
					"failed to decode sriovDevicePlugin config JSON", err)
			}
			for _, e := range cfg.ResourceList {
				r, rerr := qualifiedNICResource(e, sriovDefaultResourcePrefix)
				if rerr != nil {
					return nil, rerr
				}
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// sriovNodePolicyResources extracts the "<prefix>/<name>" extended resource of
// every SriovNetworkNodePolicy document in rendered manifest content. Objects
// of other kinds, such as the IPPool and SriovIBNetwork that accompany a
// policy, are skipped. Content renderedObjects rejects, or a policy without
// resourceName, is an error.
func sriovNodePolicyResources(rendered []byte, prefix string) ([]string, error) {
	objects, err := renderedObjects(rendered)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, object := range objects {
		var pol sriovNetworkNodePolicyDoc
		if err := decodeObject(object, &pol); err != nil {
			return nil, err
		}
		if pol.Kind != "SriovNetworkNodePolicy" {
			continue
		}
		if pol.Spec.ResourceName == "" {
			return nil, errors.New(errors.ErrCodeInternal,
				"SriovNetworkNodePolicy declares no resourceName")
		}
		out = append(out, prefix+"/"+pol.Spec.ResourceName)
	}
	return out, nil
}

// decodeObject decodes a rendered object into the typed document into.
func decodeObject(object map[string]any, into any) error {
	data, err := json.Marshal(object)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to decode manifest document", err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to decode manifest document", err)
	}
	return nil
}

// qualifiedNICResource joins a config entry into the "<prefix>/<name>"
// extended-resource form, applying the plugin's documented default prefix
// when the entry omits one. An entry with no resourceName is an error —
// "<prefix>/" is not a resource any plugin will ever advertise, and letting
// it through would make the readiness gate poll a phantom until timeout
// instead of naming the malformed config.
func qualifiedNICResource(e nicResourceEntry, defaultPrefix string) (string, error) {
	if e.ResourceName == "" {
		return "", errors.New(errors.ErrCodeInternal,
			"device-plugin config entry declares no resourceName")
	}
	prefix := e.ResourcePrefix
	if prefix == "" {
		prefix = defaultPrefix
	}
	return prefix + "/" + e.ResourceName, nil
}

// sriovResourcePrefix returns the prefix the SR-IOV Network Operator gives
// the resources its policies create: network-operator's
// sriov-network-operator.operator.resourcePrefix value, or
// SriovOperatorResourcePrefix when the values leave it unset. The operator
// registers the policy's resourceName under that prefix with the kubelet.
func sriovResourcePrefix(goCtx context.Context, dp recipe.DataProvider, ncpRef recipe.ComponentRef) (string, error) {
	values, err := recipe.GetComponentValuesWithContext(goCtx, dp, &ncpRef)
	if err != nil {
		return "", catalogReadError(goCtx, err,
			fmt.Sprintf("failed to resolve effective values for component %s", ncpRef.Name))
	}
	operatorChart, _ := values["sriov-network-operator"].(map[string]any)
	operator, _ := operatorChart["operator"].(map[string]any)
	if prefix, _ := operator["resourcePrefix"].(string); strings.TrimSpace(prefix) != "" {
		return strings.TrimSpace(prefix), nil
	}
	return SriovOperatorResourcePrefix, nil
}
