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
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// The check probes the networks the input carries, not the ones the catalog
// built into its image declares: a NAD the selected catalog renames is
// probed under its new name, so a stale NAD of the old name cannot pass it.
func TestSecondaryNetworkAttachmentProbesTheDerivedNetworks(t *testing.T) {
	cluster := newAttachmentCluster(t, attachedStatus(""), attachmentNode("gpu-a", map[string]int64{testMlnxNICs: 4}))
	ctx := attachmentContext(t, cluster.client, gb300OKERefs)
	networks := ctx.ValidationInput.Catalog.SecondaryNetworks.Networks
	if len(networks) != 1 || networks[0].Name != "rdma-net" {
		t.Fatalf("embedded networks = %+v, want the shipped rdma-net", networks)
	}
	networks[0].Name = "site-rdma-net"

	if _, err := captureExtras(t, func() error { return runSecondaryNetworkAttachment(ctx, cluster.config(testAttachmentConfig)) }); err != nil {
		t.Fatalf("runSecondaryNetworkAttachment() error = %v, want pass", err)
	}
	probes := cluster.createdProbes()
	if len(probes) != 1 {
		t.Fatalf("created %d probes, want 1", len(probes))
	}
	if got, want := probes[0].Annotations[multusNetworksAnnotation], testNetworkOperatorNamespace+"/site-rdma-net"; got != want {
		t.Errorf("probe requests network %q, want %q from the input", got, want)
	}
}

// Derived inputs that name no network skip the check, as a recipe that ships
// none does.
func TestSecondaryNetworkAttachmentSkipsWhenNoneDerived(t *testing.T) {
	ctx := attachmentContext(t, nil, nil)
	if networks := ctx.ValidationInput.Catalog.SecondaryNetworks; networks == nil || len(networks.Networks) != 0 {
		t.Fatalf("derived networks = %+v, want an empty value", networks)
	}
	extra, err := captureExtras(t, func() error { return runSecondaryNetworkAttachment(ctx, testAttachmentConfig) })
	if !validators.IsSkip(err) {
		t.Fatalf("error = %v, want skip", err)
	}
	assertExtraSubset(t, extra, map[string]string{validators.ExtraKeySkipReason: validators.SkipReasonComponentNotInRecipe})
}

// An input the check cannot trust fails it; it never falls back to the
// catalog built into the image.
func TestSecondaryNetworkAttachmentFailsClosedOnItsInputs(t *testing.T) {
	derived := func() *v1.SecondaryNetworks {
		return &v1.SecondaryNetworks{
			Networks: []v1.SecondaryNetwork{{Namespace: "apps", Name: "net", Resource: "example.com/vf",
				Kind: v1.SecondaryNetworkKindSRIOV, Source: "SriovNetwork net", RequiresPCI: true, IPAMDeclared: true,
				IPAMPools: []string{"pool"}, IPAMSubnets: []string{"10.0.0.0/24"}, IPAMUnverified: []string{"static"}}},
			PoolSubnets: map[string]string{"pool": "10.1.0.0/22"},
		}
	}
	with := func(edit func(*v1.SecondaryNetworks)) *v1.CatalogInputs {
		networks := derived()
		edit(networks)
		return &v1.CatalogInputs{SecondaryNetworks: networks}
	}
	tests := map[string]struct {
		version int
		catalog *v1.CatalogInputs
		wantSub string
	}{
		"input from a caller before version 3": {2, &v1.CatalogInputs{SecondaryNetworks: derived()}, "this check needs version 3"},
		"input without catalog inputs":         {v1.ValidationInputVersion, nil, "carries nothing derived"},
		"input without secondary networks":     {v1.ValidationInputVersion, &v1.CatalogInputs{}, "carries no secondary networks"},
		"unknown kind": {v1.ValidationInputVersion,
			with(func(n *v1.SecondaryNetworks) { n.Networks[0].Kind = "macvtap" }), "unknown kind"},
		"network without a namespace": {v1.ValidationInputVersion,
			with(func(n *v1.SecondaryNetworks) { n.Networks[0].Namespace = "" }), "without a namespace and name"},
		"network without a name": {v1.ValidationInputVersion,
			with(func(n *v1.SecondaryNetworks) { n.Networks[0].Name = "" }), "without a namespace and name"},
		"unparseable range": {v1.ValidationInputVersion,
			with(func(n *v1.SecondaryNetworks) { n.Networks[0].IPAMSubnets = []string{"10.0.0.0"} }), "unparseable range"},
		"unparseable pool subnet": {v1.ValidationInputVersion,
			with(func(n *v1.SecondaryNetworks) { n.PoolSubnets["pool"] = "pool" }), "unparseable subnet"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := &validators.Context{Ctx: t.Context(), ValidationInput: &v1.ValidationInput{InputVersion: tt.version, Catalog: tt.catalog}}
			_, err := declaredNetworks(ctx)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if err == nil || !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("declaredNetworks() error = %v, want it to contain %q", err, tt.wantSub)
			}
		})
	}

	t.Run("a valid input converts in full", func(t *testing.T) {
		ctx := &validators.Context{Ctx: t.Context(), ValidationInput: &v1.ValidationInput{
			InputVersion: v1.ValidationInputVersion, Catalog: &v1.CatalogInputs{SecondaryNetworks: derived()}}}
		got, err := declaredNetworks(ctx)
		if err != nil {
			t.Fatalf("declaredNetworks() error = %v", err)
		}
		want := declaredSecondaryNetworks{
			networks: []secondaryNetwork{{Namespace: "apps", Name: "net", Resource: "example.com/vf",
				Kind: attachmentKindSRIOV, Source: "SriovNetwork net", RequiresPCI: true, IPAMDeclared: true,
				IPAMPools: []string{"pool"}, IPAMSubnets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
				IPAMUnverified: []string{"static"}}},
			poolSubnets: map[string]netip.Prefix{"pool": netip.MustParsePrefix("10.1.0.0/22")},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("declaredNetworks() = %+v, want %+v", got, want)
		}
	})
}
