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
	"net/netip"

	"aicr.run/pkg/errors"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// secondaryNetworksInputVersion is the v1.ValidationInputVersion that carries
// v1.CatalogInputs.SecondaryNetworks.
const secondaryNetworksInputVersion = 3

// attachmentKind says how a secondary network reaches the cluster: as a NAD
// the SR-IOV Network Operator renders from a SriovNetwork or SriovIBNetwork
// (attachmentKindSRIOV), or as a NetworkAttachmentDefinition the recipe ships
// as-is (attachmentKindNAD). Whether the attachment must carry a VF's PCI
// address is secondaryNetwork.RequiresPCI, not the kind, because a shipped
// NAD can name the sriov CNI too.
type attachmentKind string

const (
	attachmentKindSRIOV attachmentKind = v1.SecondaryNetworkKindSRIOV
	attachmentKindNAD   attachmentKind = v1.SecondaryNetworkKindNAD
)

// secondaryNetwork is one NetworkAttachmentDefinition the recipe ships, as
// the caller derived it (v1.SecondaryNetwork), with its ranges parsed.
type secondaryNetwork struct {
	Namespace      string
	Name           string
	Resource       string
	Kind           attachmentKind
	Source         string
	RequiresPCI    bool
	IPAMDeclared   bool
	IPAMPools      []string
	IPAMSubnets    []netip.Prefix
	IPAMUnverified []string
}

// key is the "<namespace>/<name>" reference Multus reports in network-status.
func (n secondaryNetwork) key() string { return n.Namespace + "/" + n.Name }

// declaredSecondaryNetworks is what the recipe ships for secondary networks:
// every NAD, sorted by key, and the subnet of every nv-ipam IPPool by name.
type declaredSecondaryNetworks struct {
	networks    []secondaryNetwork
	poolSubnets map[string]netip.Prefix
}

// anyIPAM reports whether any declared network assigns an address.
func (d declaredSecondaryNetworks) anyIPAM() bool {
	for _, n := range d.networks {
		if n.IPAMDeclared {
			return true
		}
	}
	return false
}

// declaredNetworks returns the secondary networks the caller derived from the
// selected recipe catalog. This check never reads values or manifests from
// the catalog built into its image, so a NAD a layered or standalone catalog
// renames is probed under its deployed name.
//
// Errors:
//   - ErrCodeInvalidRequest when the validation input predates the derived
//     networks or carries none, or a derived range or kind does not parse.
func declaredNetworks(ctx *validators.Context) (declaredSecondaryNetworks, error) {
	inputs, err := v1.RequireCatalogInputs(ctx.ValidationInput, secondaryNetworksInputVersion)
	if err != nil {
		return declaredSecondaryNetworks{}, err
	}
	if inputs.SecondaryNetworks == nil {
		return declaredSecondaryNetworks{}, errors.New(errors.ErrCodeInvalidRequest,
			"the validation input carries no secondary networks derived from the recipe catalog, which this check needs: "+
				"the caller must derive them before the Jobs run (validator.DeriveCatalogInputs)")
	}
	derived := inputs.SecondaryNetworks
	out := declaredSecondaryNetworks{poolSubnets: make(map[string]netip.Prefix, len(derived.PoolSubnets))}
	for name, subnet := range derived.PoolSubnets {
		prefix, perr := netip.ParsePrefix(subnet)
		if perr != nil {
			return declaredSecondaryNetworks{}, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("the validation input gives IPPool %s an unparseable subnet %q", name, subnet), perr)
		}
		out.poolSubnets[name] = prefix.Masked()
	}
	for _, n := range derived.Networks {
		network, nerr := networkFromInput(n)
		if nerr != nil {
			return declaredSecondaryNetworks{}, nerr
		}
		out.networks = append(out.networks, network)
	}
	return out, nil
}

// networkFromInput converts one derived network, failing on a kind or range
// this image does not know.
func networkFromInput(n v1.SecondaryNetwork) (secondaryNetwork, error) {
	key := n.Namespace + "/" + n.Name
	kind := attachmentKind(n.Kind)
	if kind != attachmentKindSRIOV && kind != attachmentKindNAD {
		return secondaryNetwork{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("the validation input gives secondary network %s an unknown kind %q", key, n.Kind))
	}
	if n.Namespace == "" || n.Name == "" {
		return secondaryNetwork{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("the validation input names secondary network %q without a namespace and name", key))
	}
	var subnets []netip.Prefix
	for _, subnet := range n.IPAMSubnets {
		prefix, err := netip.ParsePrefix(subnet)
		if err != nil {
			return secondaryNetwork{}, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("the validation input gives secondary network %s an unparseable range %q", key, subnet), err)
		}
		subnets = append(subnets, prefix.Masked())
	}
	return secondaryNetwork{
		Namespace:      n.Namespace,
		Name:           n.Name,
		Resource:       n.Resource,
		Kind:           kind,
		Source:         n.Source,
		RequiresPCI:    n.RequiresPCI,
		IPAMDeclared:   n.IPAMDeclared,
		IPAMPools:      n.IPAMPools,
		IPAMSubnets:    subnets,
		IPAMUnverified: n.IPAMUnverified,
	}, nil
}
