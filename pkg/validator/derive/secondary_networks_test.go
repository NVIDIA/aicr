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
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	v1 "aicr.run/pkg/validator/v1"
)

const (
	sriovIBNetworksComponent     = "sriov-ib-networks"
	testNetworkOperatorNamespace = "nvidia-network-operator"
)

// railNetworks builds the n per-rail networks the NVKE manifests declare.
func railNetworks(n int, namePrefix string, source string) []secondaryNetwork {
	out := make([]secondaryNetwork, 0, n)
	for i := range n {
		out = append(out, secondaryNetwork{
			Namespace:    "default",
			Name:         fmt.Sprintf("%s%d", namePrefix, i),
			Resource:     fmt.Sprintf("nvidia.com/sriov_resource_rail_%d", i),
			Kind:         attachmentKindSRIOV,
			Source:       fmt.Sprintf("%s %s%d (component %s)", source, namePrefix, i, sriovIBNetworksComponent),
			RequiresPCI:  true,
			IPAMDeclared: true,
			IPAMPools:    []string{fmt.Sprintf("nv-ipam-pool-rail-%d", i)},
		})
	}
	return out
}

// railPools builds the n per-rail IPPool subnets, 10.255.<4i>.0/22.
func railPools(n int) map[string]netip.Prefix {
	out := map[string]netip.Prefix{}
	for i := range n {
		out[fmt.Sprintf("nv-ipam-pool-rail-%d", i)] = netip.MustParsePrefix(fmt.Sprintf("10.255.%d.0/22", 4*i))
	}
	return out
}

// TestDiscoverSecondaryNetworks_RealManifests derives the networks from the
// embedded manifests the shipped leaves reference, so discovery and the
// manifests cannot drift. It covers the three shapes that ship a NAD (NVKE
// GB200 SriovIBNetworks, NVKE Vera Rubin NVL72 SriovNetworks, the OKE GB300 raw NAD with
// empty IPAM, whose file name carries no marker) and the NicClusterPolicy
// shapes that ship none.
func TestDiscoverSecondaryNetworks_RealManifests(t *testing.T) {
	t.Parallel()

	networkOperator := func(valuesFile string, manifests ...string) recipe.ComponentRef {
		return recipe.ComponentRef{
			Name:          networkOperatorComponent,
			Namespace:     testNetworkOperatorNamespace,
			ValuesFile:    valuesFile,
			ManifestFiles: manifests,
		}
	}
	sriovIBNetworks := func(manifest string) recipe.ComponentRef {
		return recipe.ComponentRef{
			Name:          sriovIBNetworksComponent,
			Namespace:     testNetworkOperatorNamespace,
			ManifestFiles: []string{manifest},
		}
	}

	tests := []struct {
		name         string
		refs         []recipe.ComponentRef
		wantNetworks []secondaryNetwork
		wantPools    map[string]netip.Prefix
	}{
		{
			name: "NVKE GB200 SriovIBNetwork per rail",
			refs: []recipe.ComponentRef{
				networkOperator("components/network-operator/values-nvke-gb200.yaml",
					"components/network-operator/manifests/nic-cluster-policy-nvke-gb200.yaml"),
				sriovIBNetworks("components/sriov-ib-networks/manifests/nvke-gb200.yaml"),
			},
			wantNetworks: railNetworks(4, "sriov-network-rail-", kindSriovIBNetwork),
			wantPools:    railPools(4),
		},
		{
			name: "NVKE Vera Rubin NVL72 SriovNetwork per rail",
			refs: []recipe.ComponentRef{
				networkOperator("components/network-operator/values-nvke-gb200.yaml",
					"components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"),
				sriovIBNetworks("components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"),
			},
			wantNetworks: railNetworks(8, "roce-network-rail-", kindSriovNetwork),
			wantPools:    railPools(8),
		},
		{
			name: "OKE GB300 raw NAD with empty IPAM",
			refs: []recipe.ComponentRef{
				networkOperator("components/network-operator/values-oke-gb300.yaml",
					"components/network-operator/manifests/nic-cluster-policy-oke-gb300.yaml",
					"components/network-operator/manifests/rdma-net-oke-gb300.yaml",
					"components/network-operator/manifests/rdma-cni-oke-gb300.yaml"),
			},
			wantNetworks: []secondaryNetwork{{
				Namespace: testNetworkOperatorNamespace,
				Name:      "rdma-net",
				Resource:  "nvidia.com/mlnxnics",
				Kind:      attachmentKindNAD,
				Source:    "NetworkAttachmentDefinition rdma-net (component network-operator)",
			}},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "AKS NicClusterPolicy ships no NAD",
			refs: []recipe.ComponentRef{networkOperator("components/network-operator/values-aks.yaml",
				"components/network-operator/manifests/nic-cluster-policy-aks.yaml")},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "OKE GB200 NicClusterPolicy ships no NAD",
			refs: []recipe.ComponentRef{networkOperator("components/network-operator/values-oke-gb200.yaml",
				"components/network-operator/manifests/nic-cluster-policy-oke-gb200.yaml")},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "generic GB300 NicClusterPolicy ships no NAD",
			refs: []recipe.ComponentRef{networkOperator("components/network-operator/values-generic-gb300.yaml",
				"components/network-operator/manifests/nic-cluster-policy-generic-gb300.yaml")},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "Nebius B300 NicClusterPolicy ships no NAD",
			refs: []recipe.ComponentRef{networkOperator("components/network-operator/values-mk8s-b300.yaml",
				"components/network-operator/manifests/nic-cluster-policy-nebius-b300.yaml")},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name:      "no manifests at all",
			refs:      []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			wantPools: map[string]netip.Prefix{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := discoverSecondaryNetworks(context.Background(), nil, tt.refs, nil)
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if !reflect.DeepEqual(withoutDeclarations(got.networks), tt.wantNetworks) {
				t.Errorf("networks =\n%+v\nwant\n%+v", got.networks, tt.wantNetworks)
			}
			if !reflect.DeepEqual(got.poolSubnets, tt.wantPools) {
				t.Errorf("pools = %v, want %v", got.poolSubnets, tt.wantPools)
			}
		})
	}
}

// TestDiscoverSecondaryNetworks_FailsClosed proves a manifest discovery cannot
// read is an error, never "the recipe ships no network".
func TestDiscoverSecondaryNetworks_FailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		ref        recipe.ComponentRef
		wantErrSub string
	}{
		{
			name: "missing network-operator manifest",
			ref: recipe.ComponentRef{Name: networkOperatorComponent, Namespace: testNetworkOperatorNamespace,
				ManifestFiles: []string{"components/network-operator/manifests/does-not-exist.yaml"}},
			wantErrSub: "failed to load manifest",
		},
		{
			name: "missing manifest of another component",
			ref: recipe.ComponentRef{Name: "gpu-operator", Namespace: "gpu-operator",
				PreManifestFiles: []string{"components/gpu-operator/manifests/does-not-exist.yaml"}},
			wantErrSub: "failed to load manifest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := discoverSecondaryNetworks(context.Background(), nil, []recipe.ComponentRef{tt.ref}, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
				t.Fatalf("discoverSecondaryNetworks() error = %v, want substring %q", err, tt.wantErrSub)
			}
		})
	}
}

// TestParseSecondaryNetworkManifest covers the parse rules on synthetic
// documents: namespace fallbacks, resource prefixing, IPAM detection in a
// single config and a conflist, foreign API groups, and the fail-closed
// shapes.
func TestParseSecondaryNetworkManifest(t *testing.T) {
	t.Parallel()

	// releaseNS "-" renders with an empty release namespace; "" means
	// "release-ns".
	tests := []struct {
		name         string
		rendered     string
		releaseNS    string
		wantNetworks []secondaryNetwork
		wantPools    map[string]netip.Prefix
		wantErrSub   string
	}{
		{
			name: "SriovNetwork without networkNamespace uses its own namespace; prefixed resource kept",
			rendered: `apiVersion: sriovnetwork.openshift.io/v1
kind: SriovNetwork
metadata:
  name: net-a
  namespace: sriov
spec:
  resourceName: example.com/vf
  ipam: '{"type":"whereabouts","range":"10.0.0.0/24"}'
`,
			wantNetworks: []secondaryNetwork{{Namespace: "sriov", Name: "net-a", Resource: "example.com/vf",
				Kind: attachmentKindSRIOV, Source: "SriovNetwork net-a", RequiresPCI: true, IPAMDeclared: true,
				IPAMSubnets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}}},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "SriovIBNetwork with no namespace falls back to the release namespace; empty ipam",
			rendered: `apiVersion: sriovnetwork.openshift.io/v1
kind: SriovIBNetwork
metadata:
  name: ib
spec:
  resourceName: rail
`,
			wantNetworks: []secondaryNetwork{{Namespace: "release-ns", Name: "ib", Resource: "nvidia.com/rail",
				Kind: attachmentKindSRIOV, Source: "SriovIBNetwork ib", RequiresPCI: true}},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "NAD conflist with nv-ipam in a plugin, dual-stack pools; IPPool subnet masked",
			rendered: `apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: nad
  annotations:
    k8s.v1.cni.cncf.io/resourceName: nvidia.com/hostdev
spec:
  config: '{"cniVersion":"0.4.0","plugins":[{"type":"host-device","ipam":{"type":"nv-ipam","poolName":"p4, p6"}},{"type":"rdma"}]}'
---
apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
metadata:
  name: p4
spec:
  subnet: 10.9.1.7/16
`,
			wantNetworks: []secondaryNetwork{{Namespace: "release-ns", Name: "nad", Resource: "nvidia.com/hostdev",
				Kind: attachmentKindNAD, Source: "NetworkAttachmentDefinition nad", IPAMDeclared: true,
				IPAMPools: []string{"p4", "p6"}}},
			wantPools: map[string]netip.Prefix{"p4": netip.MustParsePrefix("10.9.0.0/16")},
		},
		{
			name: "NAD single config with top-level ipam; no resource annotation",
			rendered: `apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: macvlan
  namespace: apps
spec:
  config: '{"type":"macvlan","ipam":{"type":"host-local","subnet":"10.1.0.0/24"}}'
`,
			wantNetworks: []secondaryNetwork{{Namespace: "apps", Name: "macvlan", Kind: attachmentKindNAD,
				Source: "NetworkAttachmentDefinition macvlan", IPAMDeclared: true,
				IPAMSubnets: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/24")}}},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "NAD with empty config reads the node's config: no IPAM asserted",
			rendered: `apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: from-node
  namespace: apps
`,
			wantNetworks: []secondaryNetwork{{Namespace: "apps", Name: "from-node", Kind: attachmentKindNAD,
				Source: "NetworkAttachmentDefinition from-node"}},
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "recognized kinds in a foreign API group and unrelated kinds are skipped",
			rendered: `apiVersion: example.com/v1
kind: IPPool
metadata:
  name: other
spec:
  subnet: {not: a string}
---
apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
spec:
  ipam: {type: object}
`,
			wantPools: map[string]netip.Prefix{},
		},
		{
			name: "SriovNetwork without resourceName fails closed",
			rendered: `apiVersion: sriovnetwork.openshift.io/v1
kind: SriovNetwork
metadata:
  name: bad
`,
			wantErrSub: "declares no resourceName",
		},
		{
			name: "malformed spec.ipam fails closed",
			rendered: `apiVersion: sriovnetwork.openshift.io/v1
kind: SriovNetwork
metadata:
  name: bad
spec:
  resourceName: r
  ipam: '{not json'
`,
			wantErrSub: "unparseable spec.ipam",
		},
		{
			name: "malformed NAD config fails closed",
			rendered: `apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: bad
spec:
  config: '{"plugins": "nope"}'
`,
			wantErrSub: "unparseable spec.config",
		},
		{
			name: "nameless IPPool fails closed",
			rendered: `apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
spec:
  subnet: 10.0.0.0/24
`,
			wantErrSub: "IPPool declares no metadata.name",
		},
		{
			name: "nameless SriovNetwork fails closed",
			rendered: `apiVersion: sriovnetwork.openshift.io/v1
kind: SriovNetwork
spec:
  resourceName: r
`,
			wantErrSub: "SriovNetwork declares no metadata.name",
		},
		{
			name: "nameless NAD fails closed",
			rendered: `apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
spec:
  config: '{"type":"macvlan"}'
`,
			wantErrSub: "NetworkAttachmentDefinition declares no metadata.name",
		},
		{
			name:       "SriovNetwork with no namespace anywhere fails closed",
			releaseNS:  "-",
			rendered:   "apiVersion: sriovnetwork.openshift.io/v1\nkind: SriovNetwork\nmetadata:\n  name: net\nspec:\n  resourceName: r\n",
			wantErrSub: "has no networkNamespace and no namespace",
		},
		{
			name:       "NAD with no namespace anywhere fails closed",
			releaseNS:  "-",
			rendered:   "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: net\n",
			wantErrSub: "NetworkAttachmentDefinition net has no namespace",
		},
		{
			name: "IPPool with an unparseable subnet fails closed",
			rendered: `apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
metadata:
  name: pool
spec:
  subnet: ten-dot-something
`,
			wantErrSub: "unparseable subnet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			releaseNS := "release-ns"
			if tt.releaseNS == "-" {
				releaseNS = ""
			}
			networks, pools, err := parseSecondaryNetworkManifest([]byte(tt.rendered), releaseNS, SriovOperatorResourcePrefix)
			if tt.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("parseSecondaryNetworkManifest() error = %v, want substring %q", err, tt.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSecondaryNetworkManifest() error = %v", err)
			}
			if !reflect.DeepEqual(withoutDeclarations(networks), tt.wantNetworks) {
				t.Errorf("networks =\n%+v\nwant\n%+v", networks, tt.wantNetworks)
			}
			if !reflect.DeepEqual(pools, tt.wantPools) {
				t.Errorf("pools = %v, want %v", pools, tt.wantPools)
			}
		})
	}
}

// TestMergeSecondaryNetworks_Conflicts proves a NAD or pool declared twice is
// accepted only when both declarations agree on every field the check uses.
func TestMergeSecondaryNetworks_Conflicts(t *testing.T) {
	t.Parallel()

	base := secondaryNetwork{Namespace: "ns", Name: "n", Resource: "r/a", Kind: attachmentKindSRIOV, Source: "net n",
		IPAMDeclared: true, IPAMPools: []string{"p1"}}

	tests := []struct {
		name    string
		mutate  func(*secondaryNetwork)
		wantErr bool
	}{
		{name: "identical redeclaration", mutate: func(*secondaryNetwork) {}},
		{name: "different source only", mutate: func(n *secondaryNetwork) { n.Source = "elsewhere" }},
		{name: "resource", mutate: func(n *secondaryNetwork) { n.Resource = "r/b" }, wantErr: true},
		{name: "kind", mutate: func(n *secondaryNetwork) { n.Kind = attachmentKindNAD }, wantErr: true},
		{name: "IPAM declared", mutate: func(n *secondaryNetwork) { n.IPAMDeclared = false }, wantErr: true},
		{name: "IPAM pools", mutate: func(n *secondaryNetwork) { n.IPAMPools = []string{"p1", "p2"} }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			byKey := map[string]secondaryNetwork{}
			if err := mergeSecondaryNetworks(byKey, []secondaryNetwork{base}, "c1"); err != nil {
				t.Fatalf("first merge error = %v", err)
			}
			second := base
			second.IPAMPools = append([]string(nil), base.IPAMPools...)
			tt.mutate(&second)
			err := mergeSecondaryNetworks(byKey, []secondaryNetwork{second}, "c2")
			if (err != nil) != tt.wantErr {
				t.Errorf("second merge error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}

	pools := map[string]netip.Prefix{"p": netip.MustParsePrefix("10.0.0.0/24")}
	if err := mergePoolSubnets(pools, map[string]netip.Prefix{"p": netip.MustParsePrefix("10.0.0.0/24")}); err != nil {
		t.Errorf("identical pool error = %v, want nil", err)
	}
	if err := mergePoolSubnets(pools, map[string]netip.Prefix{"p": netip.MustParsePrefix("10.0.1.0/24")}); err == nil {
		t.Error("conflicting pool error = nil, want error")
	}
}

// TestDiscoverSecondaryNetworks_SyntheticData covers discovery over data no
// shipped recipe carries: a component outside the fabric owners whose
// manifest names a NAD kind at column 0 is rendered and found, and two
// components declaring the same NAD differently fail.
func TestDiscoverSecondaryNetworks_SyntheticData(t *testing.T) {
	t.Parallel()

	nad := func(resource string) []byte {
		return []byte(`apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: shared
  namespace: apps
  annotations:
    k8s.v1.cni.cncf.io/resourceName: ` + resource + `
spec:
  config: '{"cniVersion":"0.3.1","type":"host-device","ipam":{}}'
`)
	}
	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/manifests/nad.yaml":   nad("example.com/vf_a"),
		"components/other-nets/manifests/nad.yaml":    nad("example.com/vf_b"),
		"components/custom-nets/manifests/plain.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"),
	})
	custom := recipe.ComponentRef{Name: "custom-nets", Namespace: "custom", ManifestFiles: []string{
		"components/custom-nets/manifests/plain.yaml", "components/custom-nets/manifests/nad.yaml",
	}}
	other := recipe.ComponentRef{Name: "other-nets", Namespace: "other", ManifestFiles: []string{"components/other-nets/manifests/nad.yaml"}}

	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{custom}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	want := []secondaryNetwork{{Namespace: "apps", Name: "shared", Resource: "example.com/vf_a", Kind: attachmentKindNAD,
		Source: "NetworkAttachmentDefinition shared (component custom-nets)"}}
	if !reflect.DeepEqual(withoutDeclarations(got.networks), want) {
		t.Errorf("networks = %+v, want %+v", got.networks, want)
	}

	_, err = discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{custom, other}, nil)
	if err == nil || !strings.Contains(err.Error(), "apps/shared is declared twice with different content") {
		t.Errorf("discoverSecondaryNetworks() error = %v, want the duplicate-declaration failure", err)
	}
}

// TestShippedLeavesDeclareAttachmentCheck ties the check to the catalog: a
// leaf that ships a secondary network must run secondary-network-attachment
// in its deployment phase, and a leaf that runs it must ship one, so a new
// SR-IOV leaf cannot reintroduce the #3474 blind spot and the check is never
// declared where it can only skip.
func TestShippedLeavesDeclareAttachmentCheck(t *testing.T) {
	t.Parallel()

	leaves, err := recipe.ResolveLeaves(context.Background(), recipe.ResolveLeavesOptions{})
	if err != nil {
		t.Fatalf("ResolveLeaves() error = %v", err)
	}
	var shipping []string
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Errorf("leaf %s failed to resolve: %v", leaf.Entry.Name, leaf.Err)
			continue
		}
		declared, derr := SecondaryNetworks(context.Background(), nil, leaf.Result.ComponentRefs)
		if derr != nil {
			t.Errorf("leaf %s: SecondaryNetworks() error = %v", leaf.Entry.Name, derr)
			continue
		}
		var checks []string
		if v := leaf.Result.Validation; v != nil && v.Deployment != nil {
			checks = v.Deployment.Checks
		}
		ships, runs := len(declared.Networks) > 0, slices.Contains(checks, v1.SecondaryNetworkAttachmentCheckName)
		if ships {
			shipping = append(shipping, leaf.Entry.Name)
		}
		switch {
		case ships && !runs:
			t.Errorf("leaf %s ships secondary network(s) %v but its deployment checks %v omit %s",
				leaf.Entry.Name, declared.Networks, checks, v1.SecondaryNetworkAttachmentCheckName)
		case runs && !ships:
			t.Errorf("leaf %s declares %s but ships no secondary network, so the check can only skip",
				leaf.Entry.Name, v1.SecondaryNetworkAttachmentCheckName)
		}
	}
	if len(shipping) == 0 {
		t.Fatal("no leaf ships a secondary network; discovery or the catalog changed and this test proves nothing")
	}
	t.Logf("leaves shipping a secondary network: %v", shipping)
}

func networkKeys(networks []secondaryNetwork) []string {
	out := make([]string, 0, len(networks))
	for _, n := range networks {
		out = append(out, n.key())
	}
	return out
}

// withoutDeclarations clears each network's declaration fingerprint, which
// TestMergeSecondaryNetworks_Conflicts and the duplicate cases cover, so the
// remaining fields compare as literals.
func withoutDeclarations(networks []secondaryNetwork) []secondaryNetwork {
	out := make([]secondaryNetwork, 0, len(networks))
	for _, n := range networks {
		n.declaration = ""
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// TestDiscoverSecondaryNetworks_FormattingAndConflicts covers selection that
// does not depend on how a manifest writes its kind (quoted, or JSON), and the
// duplicate rules: the same NAD declared by two components with different
// CNI configs fails, an identical declaration formatted differently does not,
// and two IPPools of one name with different subnets in one file fail.
func TestDiscoverSecondaryNetworks_FormattingAndConflicts(t *testing.T) {
	t.Parallel()

	quoted := []byte(`apiVersion: "k8s.cni.cncf.io/v1"
kind: "NetworkAttachmentDefinition"
metadata:
  name: quoted
  namespace: apps
spec:
  config: '{"type":"macvlan","ipam":{"type":"host-local","subnet":"10.1.0.0/24"}}'
`)
	jsonDoc := []byte(`{"apiVersion": "k8s.cni.cncf.io/v1", "kind": "NetworkAttachmentDefinition",
 "metadata": {"name": "flow", "namespace": "apps"}, "spec": {"config": "{\"type\": \"macvlan\"}"}}
`)
	rail := func(vlan int, spacing string) []byte {
		return []byte(fmt.Sprintf(`apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: rail
  namespace: apps
spec:
  config: '{"type":"macvlan",%s"vlan":%d}'
`, spacing, vlan))
	}
	pools := func(second string) []byte {
		return []byte(`apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
metadata:
  name: p
spec:
  subnet: 10.0.0.0/24
---
apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
metadata:
  name: p
spec:
  subnet: ` + second + `
`)
	}
	dp := providertest.NewMap(map[string][]byte{
		"components/a/manifests/quoted.yaml":     quoted,
		"components/a/manifests/flow.json":       jsonDoc,
		"components/a/manifests/rail.yaml":       rail(10, ""),
		"components/b/manifests/rail-same.yaml":  rail(10, "  "),
		"components/b/manifests/rail-vlan.yaml":  rail(20, ""),
		"components/c/manifests/pools-same.yaml": pools("10.0.0.7/24"),
		"components/c/manifests/pools-diff.yaml": pools("10.0.1.0/24"),
	})
	ref := func(component string, files ...string) recipe.ComponentRef {
		paths := make([]string, 0, len(files))
		for _, f := range files {
			paths = append(paths, "components/"+component+"/manifests/"+f)
		}
		return recipe.ComponentRef{Name: component, Namespace: component, ManifestFiles: paths}
	}

	tests := []struct {
		name       string
		refs       []recipe.ComponentRef
		wantKeys   []string
		wantPools  map[string]netip.Prefix
		wantErrSub string
	}{
		{name: "quoted kind and JSON form are found", refs: []recipe.ComponentRef{ref("a", "quoted.yaml", "flow.json")},
			wantKeys: []string{"apps/flow", "apps/quoted"}},
		{name: "identical declarations formatted differently merge",
			refs: []recipe.ComponentRef{ref("a", "rail.yaml"), ref("b", "rail-same.yaml")}, wantKeys: []string{"apps/rail"}},
		{name: "the same NAD with a different CNI config fails",
			refs:       []recipe.ComponentRef{ref("a", "rail.yaml"), ref("b", "rail-vlan.yaml")},
			wantErrSub: "apps/rail is declared twice with different content"},
		{name: "one IPPool name, the same masked subnet, merges", refs: []recipe.ComponentRef{ref("c", "pools-same.yaml")},
			wantPools: map[string]netip.Prefix{"p": netip.MustParsePrefix("10.0.0.0/24")}},
		{name: "one IPPool name with two subnets in one file fails", refs: []recipe.ComponentRef{ref("c", "pools-diff.yaml")},
			wantErrSub: "IPPool p is declared twice with different subnets"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := discoverSecondaryNetworks(context.Background(), dp, tt.refs, nil)
			if tt.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("discoverSecondaryNetworks() error = %v, want substring %q", err, tt.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := networkKeys(got.networks); strings.Join(keys, ",") != strings.Join(tt.wantKeys, ",") {
				t.Errorf("networks = %v, want %v", keys, tt.wantKeys)
			}
			wantPools := tt.wantPools
			if wantPools == nil {
				wantPools = map[string]netip.Prefix{}
			}
			if !reflect.DeepEqual(got.poolSubnets, wantPools) {
				t.Errorf("pools = %v, want %v", got.poolSubnets, wantPools)
			}
		})
	}
}

// TestParseNADConfig covers what discovery reads from a CNI config: the IPAM
// range of each supported type, the types whose range it does not read, a
// malformed range, and whether a plugin is the sriov or ib-sriov CNI.
func TestParseNADConfig(t *testing.T) {
	t.Parallel()

	prefixes := func(cidrs ...string) []netip.Prefix {
		out := make([]netip.Prefix, 0, len(cidrs))
		for _, c := range cidrs {
			out = append(out, netip.MustParsePrefix(c))
		}
		return out
	}
	tests := []struct {
		name           string
		config         string
		wantPCI        bool
		wantDeclared   bool
		wantSubnets    []netip.Prefix
		wantPools      []string
		wantUnverified []string
		wantErrSub     string
	}{
		{name: "host-local subnet and ranges", wantDeclared: true,
			config:      `{"type":"macvlan","ipam":{"type":"host-local","subnet":"10.1.0.0/24","ranges":[[{"subnet":"10.2.0.0/24"}],[{"subnet":"fd00::/64"}]]}}`,
			wantSubnets: prefixes("10.1.0.0/24", "10.2.0.0/24", "fd00::/64")},
		{name: "whereabouts range with start and end, and ipRanges", wantDeclared: true,
			config:      `{"type":"macvlan","ipam":{"type":"whereabouts","range":"192.168.2.225-192.168.2.230/28","ipRanges":[{"range":"10.3.0.0/16"}]}}`,
			wantSubnets: prefixes("192.168.2.224/28", "10.3.0.0/16")},
		{name: "nv-ipam pools", wantDeclared: true,
			config: `{"type":"macvlan","ipam":{"type":"nv-ipam","poolName":"a,b"}}`, wantPools: []string{"a", "b"}},
		{name: "an IPAM type whose range is not read", wantDeclared: true,
			config: `{"type":"macvlan","ipam":{"type":"dhcp"}}`, wantUnverified: []string{"dhcp"}},
		{name: "host-local without a range", wantDeclared: true,
			config: `{"type":"macvlan","ipam":{"type":"host-local"}}`, wantUnverified: []string{"host-local"}},
		{name: "malformed range fails", config: `{"type":"macvlan","ipam":{"type":"host-local","subnet":"10.1.0/24"}}`,
			wantErrSub: "unparseable IPAM range"},
		{name: "sriov in a conflist needs a PCI address", wantPCI: true, wantDeclared: true,
			config:         `{"cniVersion":"0.4.0","plugins":[{"type":"sriov","ipam":{"type":"static"}},{"type":"tuning"}]}`,
			wantUnverified: []string{"static"}},
		{name: "ib-sriov needs a PCI address", wantPCI: true, config: `{"type":"ib-sriov"}`},
		{name: "host-device needs none", config: `{"cniVersion":"0.3.1","plugins":[{"type":"host-device","ipam":{}},{"type":"rdma"}]}`},
		{name: "a conflist's top-level object is not a plugin",
			config: `{"cniVersion":"0.4.0","type":"sriov","ipam":{"type":"host-local","subnet":"10.9.0.0/24"},"plugins":[{"type":"host-device"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseNADConfig(tt.config)
			if tt.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("parseNADConfig() error = %v, want substring %q", err, tt.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseNADConfig() error = %v", err)
			}
			if got.requiresPCI != tt.wantPCI || got.ipam.declared != tt.wantDeclared {
				t.Errorf("requiresPCI = %v, declared = %v; want %v, %v", got.requiresPCI, got.ipam.declared, tt.wantPCI, tt.wantDeclared)
			}
			if !reflect.DeepEqual(got.ipam.subnets, tt.wantSubnets) || !reflect.DeepEqual(got.ipam.pools, tt.wantPools) ||
				!reflect.DeepEqual(got.ipam.unverified, tt.wantUnverified) {

				t.Errorf("ipam = %+v, want subnets %v pools %v unverified %v", got.ipam, tt.wantSubnets, tt.wantPools, tt.wantUnverified)
			}
		})
	}
}

// TestDiscoverSecondaryNetworks_Templated covers kinds no raw text names: a
// templated manifest renders with its component's values, so a kind that
// only a value supplies is found; an untemplated file without a kind name is
// skipped without resolving its component's values, while a templated file
// whose values cannot be resolved fails discovery instead of reading as
// "no network".
func TestDiscoverSecondaryNetworks_Templated(t *testing.T) {
	t.Parallel()

	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/values.yaml": []byte("kind: NetworkAttachmentDefinition\n"),
		"components/custom-nets/manifests/templated.yaml": []byte(`apiVersion: k8s.cni.cncf.io/v1
kind: {{ index .Values "custom-nets" "kind" }}
metadata:
  name: from-values
  namespace: {{ .Release.Namespace }}
spec:
  config: '{"type":"macvlan"}'
`),
		"components/plain/manifests/configmap.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: plain\n"),
		"components/plain/manifests/templated.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Namespace }}\n"),
	})
	custom := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps",
		ValuesFile: "components/custom-nets/values.yaml", ManifestFiles: []string{"components/custom-nets/manifests/templated.yaml"}}

	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{custom}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	if keys := networkKeys(got.networks); strings.Join(keys, ",") != "apps/from-values" {
		t.Errorf("networks = %v, want the NAD whose kind comes from values", keys)
	}

	unresolvable := func(files ...string) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "plain", Namespace: "plain",
			ValuesFile: "components/plain/values-only-in-data.yaml", ManifestFiles: files}
	}
	if _, err := discoverSecondaryNetworks(context.Background(), dp,
		[]recipe.ComponentRef{unresolvable("components/plain/manifests/configmap.yaml")}, nil); err != nil {
		t.Errorf("an untemplated file without a kind name failed discovery: %v", err)
	}
	if _, err := discoverSecondaryNetworks(context.Background(), dp,
		[]recipe.ComponentRef{unresolvable("components/plain/manifests/templated.yaml")}, nil); err == nil {
		t.Error("a templated file whose values cannot be resolved passed discovery, want an error")
	}
}

// SecondaryNetworks gives the caller's input the networks of the enabled refs
// in wire form, and an empty value, not nil, when they ship none.
func TestSecondaryNetworks(t *testing.T) {
	t.Parallel()

	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/manifests/nad.yaml": []byte(`apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: shared
  namespace: apps
  annotations:
    k8s.v1.cni.cncf.io/resourceName: example.com/vf
spec:
  config: '{"cniVersion":"1.0.0","plugins":[{"type":"sriov","ipam":{"type":"nv-ipam","poolName":"pool-a"}},{"type":"tuning","ipam":{"type":"host-local","subnet":"10.1.0.7/24"}},{"type":"tuning","ipam":{"type":"static"}}]}'
---
apiVersion: nv-ipam.nvidia.com/v1alpha1
kind: IPPool
metadata:
  name: pool-a
spec:
  subnet: 10.2.0.0/22
`),
	})
	ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "custom", ManifestFiles: []string{"components/custom-nets/manifests/nad.yaml"}}

	got, err := SecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref})
	if err != nil {
		t.Fatalf("SecondaryNetworks() error = %v", err)
	}
	want := &v1.SecondaryNetworks{
		Networks: []v1.SecondaryNetwork{{Namespace: "apps", Name: "shared", Resource: "example.com/vf",
			Kind: v1.SecondaryNetworkKindNAD, Source: "NetworkAttachmentDefinition shared (component custom-nets)",
			RequiresPCI: true, IPAMDeclared: true, IPAMPools: []string{"pool-a"},
			IPAMSubnets: []string{"10.1.0.0/24"}, IPAMUnverified: []string{"static"}}},
		PoolSubnets: map[string]string{"pool-a": "10.2.0.0/22"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SecondaryNetworks() = %+v, want %+v", got, want)
	}

	disabled := ref
	disabled.Overrides = map[string]any{"enabled": false}
	got, err = SecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{disabled})
	if err != nil || got == nil || len(got.Networks) != 0 || len(got.PoolSubnets) != 0 {
		t.Errorf("SecondaryNetworks(disabled ref) = %+v, %v; want an empty value", got, err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = SecondaryNetworks(canceled, dp, []recipe.ComponentRef{ref})
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	// A ref with no manifest reads nothing, so only the loop's own check
	// reports the canceled context; SecondaryNetworks would report it on
	// entry, so the loop is called directly.
	_, err = discoverSecondaryNetworks(canceled, dp, []recipe.ComponentRef{{Name: "gpu-operator"}}, nil)
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
}

// A network wrapped in a List is discovered, as the deployment applies it.
func TestDiscoverSecondaryNetworks_FollowsLists(t *testing.T) {
	t.Parallel()

	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/manifests/list.yaml": []byte(`apiVersion: v1
kind: List
items:
- apiVersion: k8s.cni.cncf.io/v1
  kind: NetworkAttachmentDefinition
  metadata:
    name: listed
    namespace: apps
  spec:
    config: '{"type":"macvlan"}'
`),
	})
	ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "custom", ManifestFiles: []string{"components/custom-nets/manifests/list.yaml"}}
	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	if keys := networkKeys(got.networks); strings.Join(keys, ",") != "apps/listed" {
		t.Errorf("networks = %v, want the NAD inside the List", keys)
	}
}

// The SR-IOV operator registers an unprefixed resourceName under its
// configured prefix, so the attachment check must probe the resource the
// fabric check waits for, not the default prefix.
func TestDiscoverSecondaryNetworks_ConfiguredSriovPrefix(t *testing.T) {
	t.Parallel()
	ncp := recipe.ComponentRef{
		Name:          networkOperatorComponent,
		Namespace:     testNetworkOperatorNamespace,
		ValuesFile:    "components/network-operator/values-nvke-gb200.yaml",
		ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-nvke-gb200.yaml"},
		Overrides:     map[string]any{"sriov-network-operator": map[string]any{"operator": map[string]any{"resourcePrefix": "example.com"}}},
	}
	refs := []recipe.ComponentRef{ncp, {
		Name:          sriovIBNetworksComponent,
		Namespace:     testNetworkOperatorNamespace,
		ManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-gb200.yaml"},
	}}
	got, err := discoverSecondaryNetworks(t.Context(), nil, refs, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	// A bundle that leaves the operator out deploys the networks without
	// its configured prefix, so they request the operator's default.
	omitted, err := discoverSecondaryNetworks(t.Context(), nil, refs,
		&Deployment{Deployer: "helm", Components: map[string]bool{sriovIBNetworksComponent: true}})
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() without the operator error = %v", err)
	}
	if len(omitted.networks) != len(got.networks) {
		t.Fatalf("without the operator, %d networks derived, want %d", len(omitted.networks), len(got.networks))
	}
	for _, n := range omitted.networks {
		if !strings.HasPrefix(n.Resource, SriovOperatorResourcePrefix+"/") {
			t.Errorf("without the operator, network %s probes %s; want the default %s/ prefix", n.Name, n.Resource, SriovOperatorResourcePrefix)
		}
	}
	fabric, err := RDMAFabricResources(t.Context(), nil, ncp, refs)
	if err != nil {
		t.Fatalf("RDMAFabricResources() error = %v", err)
	}
	if len(got.networks) == 0 {
		t.Fatal("no networks derived")
	}
	for _, n := range got.networks {
		if !strings.HasPrefix(n.Resource, "example.com/") || !slices.Contains(fabric, n.Resource) {
			t.Errorf("network %s probes %s; want an example.com/ resource the fabric check waits for (%v)", n.Name, n.Resource, fabric)
		}
	}
}

// Scalars decode as Kubernetes decodes them: an unquoted date is the NAD's
// name, not a timestamp the probe would turn into another name.
func TestParseSecondaryNetworkManifest_KubernetesScalars(t *testing.T) {
	t.Parallel()
	rendered := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: 2026-12-08\n" +
		"  namespace: apps\n  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: ''\n"
	networks, _, err := parseSecondaryNetworkManifest([]byte(rendered), "apps", SriovOperatorResourcePrefix)
	if err != nil {
		t.Fatalf("parseSecondaryNetworkManifest() error = %v", err)
	}
	if len(networks) != 1 || networks[0].Name != "2026-12-08" {
		t.Fatalf("networks = %+v, want one named 2026-12-08", networks)
	}
}

// A leading YAML directive is dropped by the bundle's re-emit, so Helm
// deploys the NAD; discovery must derive it, and the date-shaped name still
// stays the string the cluster stores.
func TestParseSecondaryNetworkManifest_LeadingDirective(t *testing.T) {
	t.Parallel()
	rendered := "%YAML 1.1\n---\napiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: 2026-12-08\n" +
		"  namespace: apps\n  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: ''\n"
	networks, _, err := parseSecondaryNetworkManifest([]byte(rendered), "apps", SriovOperatorResourcePrefix)
	if err != nil {
		t.Fatalf("parseSecondaryNetworkManifest() error = %v", err)
	}
	if len(networks) != 1 || networks[0].Name != "2026-12-08" {
		t.Fatalf("networks = %+v, want one named 2026-12-08", networks)
	}
}

// Discovery selects objects by their decoded kind, not by how the source
// spells it: an escaped kind in an untemplated file, which Helm deploys as a
// NetworkAttachmentDefinition, is a network to probe.
func TestDiscoverSecondaryNetworks_KindSpelledWithAnEscape(t *testing.T) {
	t.Parallel()
	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/manifests/nad.yaml": []byte("apiVersion: k8s.cni.cncf.io/v1\n" +
			"kind: \"NetworkAttachment\\u0044efinition\"\nmetadata:\n  name: rdma-net\n" +
			"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"),
	})
	ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps",
		ManifestFiles: []string{"components/custom-nets/manifests/nad.yaml"}}
	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	if keys := networkKeys(got.networks); strings.Join(keys, ",") != "apps/rdma-net" {
		t.Errorf("networks = %v, want the NAD whose kind is spelled with an escape", keys)
	}
}

// Helm deploys neither a chart's notes nor its partials, so neither names a
// network: plain-text notes must not fail discovery, and a NAD in a partial
// must not be probed.
func TestDiscoverSecondaryNetworks_SkipsHelmNotesAndPartials(t *testing.T) {
	t.Parallel()
	nad := func(name string) []byte {
		return []byte("apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: " + name +
			"\n  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n")
	}
	dp := providertest.NewMap(map[string][]byte{
		"components/custom-nets/manifests/NOTES.txt":      []byte("Thank you for installing the networks.\n"),
		"components/custom-nets/manifests/_fragment.yaml": nad("unused-net"),
		"components/custom-nets/manifests/nad.yaml":       nad("site-net"),
	})
	ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", ManifestFiles: []string{
		"components/custom-nets/manifests/NOTES.txt",
		"components/custom-nets/manifests/_fragment.yaml",
		"components/custom-nets/manifests/nad.yaml",
	}}
	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	if keys := networkKeys(got.networks); strings.Join(keys, ",") != "apps/site-net" {
		t.Errorf("networks = %v, want only the NAD Helm deploys", keys)
	}
}

// As the Kubernetes decoder does, an item of a typed list takes the list's
// kind and apiVersion when both are empty, whether absent or "".
func TestDiscoverSecondaryNetworks_TypedListItemWithoutKind(t *testing.T) {
	t.Parallel()
	item := "  metadata:\n    name: site-net\n    annotations:\n      k8s.v1.cni.cncf.io/resourceName: example.com/vf\n" +
		"  spec:\n    config: '{\"type\":\"macvlan\"}'\n"
	for name, header := range map[string]string{
		"keys omitted":  "- ",
		"empty strings": "- kind: \"\"\n  apiVersion: \"\"\n  ",
	} {
		manifest := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinitionList\nitems:\n" + header + strings.TrimPrefix(item, "  ")
		dp := providertest.NewMap(map[string][]byte{"components/custom-nets/manifests/nads.yaml": []byte(manifest)})
		ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps",
			ManifestFiles: []string{"components/custom-nets/manifests/nads.yaml"}}
		got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
		if err != nil {
			t.Fatalf("%s: discoverSecondaryNetworks() error = %v", name, err)
		}
		if keys := networkKeys(got.networks); strings.Join(keys, ",") != "apps/site-net" {
			t.Errorf("%s: networks = %v, want the listed NAD", name, keys)
		}
	}
}

// Helm's default, which Flux uses when it renders a manifest chart in the
// cluster, returns its fallback for an explicit false; the local bundle
// formats keep the false. A network one rendering deploys and the other
// omits makes the deployed networks depend on the deployer, so discovery
// fails rather than read either rendering as the recipe's networks.
func TestDiscoverSecondaryNetworks_DeployerDependentNetwork(t *testing.T) {
	t.Parallel()
	nad := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: rdma-net\n" +
		"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	tests := []struct {
		name     string
		gate     string
		enabled  bool
		wantKeys string
		wantErr  bool
	}{
		{"default true over an explicit false", `{{- if default true (index .Values "custom-nets").rdmaCni.enabled }}`, false, "", true},
		{"default true over true", `{{- if default true (index .Values "custom-nets").rdmaCni.enabled }}`, true, "apps/rdma-net", false},
		{"explicit if over false", `{{- if (index .Values "custom-nets").rdmaCni.enabled }}`, false, "", false},
	}
	// Flux renders the manifests in a chart of its own, so a name built
	// from .Chart.Name or .Chart.Version depends on the deployer, except
	// where the chart names agree: a manifest-only component's Flux chart
	// carries its name.
	t.Run("names from the chart", func(t *testing.T) {
		t.Parallel()
		withChart := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", Chart: "upstream",
			Source: "https://example.invalid/charts", Version: "1.2.3"}
		manifestOnly := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps"}
		for _, tc := range []struct {
			name, nadName string
			ref           recipe.ComponentRef
			wantKeys      string
			wantErr       bool
		}{
			{"chart name with an upstream chart", "{{ .Chart.Name }}-net", withChart, "", true},
			{"chart name of a manifest-only component", "{{ .Chart.Name }}-net", manifestOnly, "apps/custom-nets-net", false},
			{"chart version", `net-{{ .Chart.Version | replace "." "-" }}`, manifestOnly, "", true},
			// The local chart version (0.1.0) and the development version
			// share their first character; the bundle's real one may not.
			{"first character of the chart version", `net-v{{ printf "%.1s" .Chart.Version }}`, manifestOnly, "", true},
		} {
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(strings.Replace(nad, "name: rdma-net", "name: "+tc.nadName, 1))})
			ref := tc.ref
			ref.ManifestFiles = []string{path}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tc.wantErr {
				if err == nil {
					t.Errorf("%s: discoverSecondaryNetworks() = %v, want an error", tc.name, networkKeys(got.networks))
					continue
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				continue
			}
			if err != nil {
				t.Errorf("%s: discoverSecondaryNetworks() error = %v", tc.name, err)
				continue
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != tc.wantKeys {
				t.Errorf("%s: networks = %q, want %q", tc.name, keys, tc.wantKeys)
			}
		}
	})

	// Flux deploying an IPPool the local formats leave out, beside a network
	// both render, also makes the networks deployed depend on the deployer.
	t.Run("pool only Flux deploys", func(t *testing.T) {
		t.Parallel()
		path := "components/custom-nets/manifests/nad.yaml"
		template := strings.Replace(nad, "name: rdma-net", "name: rdma-net\n  namespace: apps", 1) +
			"{{- if default true (index .Values \"custom-nets\").rdmaCni.enabled }}\n---\n" +
			"apiVersion: nv-ipam.nvidia.com/v1alpha1\nkind: IPPool\nmetadata:\n  name: pool-a\nspec:\n  subnet: 10.2.0.0/22\n{{- end }}\n"
		dp := providertest.NewMap(map[string][]byte{path: []byte(template)})
		ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", ManifestFiles: []string{path},
			Overrides: map[string]any{"rdmaCni": map[string]any{"enabled": false}}}
		got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
		if err == nil {
			t.Fatalf("discoverSecondaryNetworks() = %v, %v, want an error", networkKeys(got.networks), got.poolSubnets)
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})

	// Flux packages pre-manifests in a chart named <component>-pre, so a
	// pre-manifest network named from .Chart.Name depends on the deployer
	// even for a manifest-only component.
	t.Run("pre-manifest named from the chart", func(t *testing.T) {
		t.Parallel()
		path := "components/custom-nets/manifests/nad.yaml"
		dp := providertest.NewMap(map[string][]byte{path: []byte(strings.Replace(nad, "name: rdma-net", "name: {{ .Chart.Name }}-net", 1))})
		ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", PreManifestFiles: []string{path}}
		got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
		if err == nil {
			t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})

	// The same networks in a different document order are the same
	// declaration: both renders deploy them.
	t.Run("same networks in another order", func(t *testing.T) {
		t.Parallel()
		named := func(name string) string { return strings.Replace(nad, "name: rdma-net", "name: "+name, 1) }
		path := "components/custom-nets/manifests/rails.yaml"
		template := `{{- if default true (index .Values "custom-nets").rdmaCni.enabled }}` + "\n" +
			named("rail-0") + "---\n" + named("rail-1") + "{{- else }}\n" + named("rail-1") + "---\n" + named("rail-0") + "{{- end }}\n"
		dp := providertest.NewMap(map[string][]byte{path: []byte(template)})
		ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", ManifestFiles: []string{path},
			Overrides: map[string]any{"rdmaCni": map[string]any{"enabled": false}}}
		got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
		if err != nil {
			t.Fatalf("discoverSecondaryNetworks() error = %v", err)
		}
		if keys := strings.Join(networkKeys(got.networks), ","); keys != "apps/rail-0,apps/rail-1" {
			t.Errorf("networks = %q, want apps/rail-0,apps/rail-1", keys)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(tt.gate + "\n" + nad + "{{- end }}\n")})
			ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", ManifestFiles: []string{path},
				Overrides: map[string]any{"rdmaCni": map[string]any{"enabled": tt.enabled}}}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !strings.Contains(err.Error(), path) {
					t.Errorf("error %q does not name %s", err, path)
				}
				if strings.Contains(err.Error(), "hasKey") {
					t.Errorf("error %q suggests hasKey, which the renderer does not define", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != tt.wantKeys {
				t.Errorf("networks = %q, want %q", keys, tt.wantKeys)
			}
		})
	}
}

// Deployment inputs validation cannot know, the Flux chart version and the
// release namespace of a component that names none, are probed by rendering;
// an empty Flux rendering is still compared, and a use of those inputs that
// does not reach a network leaves discovery alone.
func TestDiscoverSecondaryNetworks_UnknownDeploymentInputs(t *testing.T) {
	t.Parallel()
	nad := func(name, namespace string) string {
		doc := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: " + name + "\n"
		if namespace != "" {
			doc += "  namespace: " + namespace + "\n"
		}
		return doc + "  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	}
	tests := []struct {
		name      string
		template  string
		namespace string
		enabled   bool
		wantKeys  string
		wantErr   string
	}{
		{"network only the local formats emit", `{{- if not (default true (index .Values "custom-nets").rdmaCni.enabled) }}` + "\n" +
			nad("rdma-net", "") + "{{- end }}\n", "apps", false, "", "declares different secondary networks"},
		{"namespace defaulted from an unknown release namespace", nad("rdma-net", `{{ default "default" .Release.Namespace }}`), "",
			false, "", "declares different secondary networks"},
		{"namespace defaulted from a known release namespace", nad("rdma-net", `{{ default "default" .Release.Namespace }}`), "apps",
			false, "apps/rdma-net", ""},
		{"chart version in a variable of another object", `{{- $chartVersion := .Chart.Version }}` + "\n" +
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: build-info\ndata:\n  version: {{ $chartVersion | quote }}\n---\n" +
			nad("rdma-net", ""), "apps", false, "apps/rdma-net", ""},
		{"chart version as printed text", strings.Replace(nad("rdma-net", ""), "metadata:\n",
			"metadata:\n  labels:\n    helm.sh/chart: {{ printf \"%s-%s\" .Chart.Name .Chart.Version | replace \"+\" \"_\" | trunc 63 | trimSuffix \"-\" }}\n", 1),
			"apps", false, "apps/rdma-net", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(tt.template)})
			ref := recipe.ComponentRef{Name: "custom-nets", Namespace: tt.namespace, ManifestFiles: []string{path},
				Overrides: map[string]any{"rdmaCni": map[string]any{"enabled": tt.enabled}}}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), path) {
					t.Errorf("error %q does not name %s and %q", err, path, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != tt.wantKeys {
				t.Errorf("networks = %q, want %q", keys, tt.wantKeys)
			}
		})
	}
}

// A Flux probe value is a guess, so a manifest that fails to render under one
// is left out of the comparison; a failure under the local render is still an
// error.
func TestDiscoverSecondaryNetworks_ProbeRenderFailure(t *testing.T) {
	t.Parallel()
	nad := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: rdma-net\n" +
		"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	guard := func(prefix string) string {
		return `{{- if eq (printf "%.1s" .Chart.Version) "` + prefix + `" }}{{ fail "unsupported chart version" }}{{- end }}` + "\n" +
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: build-info\n---\n" + nad
	}
	for _, tt := range []struct {
		name, template string
		wantErr        bool
	}{
		{"fails only under a probe version", guard("0"), false},
		{"fails under the local version", guard("1"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(tt.template)})
			ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", Chart: "upstream",
				Source: "https://example.invalid/charts", Version: "1.2.3", ManifestFiles: []string{path}}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != "apps/rdma-net" {
				t.Errorf("networks = %q, want apps/rdma-net", keys)
			}
		})
	}
}

// A Flux rendering that renders but does not decode is a probe artifact too
// and is left out, whether or not the manifest declares a network; a local
// rendering that does not decode is still an error.
func TestDiscoverSecondaryNetworks_ProbeDecodeFailure(t *testing.T) {
	t.Parallel()
	nad := "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: rdma-net\n" +
		"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	configMap := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: build-info\n"
	garbled := func(prefix string) string {
		return `{{- if eq (printf "%.1s" .Chart.Version) "` + prefix + `" }}` + "\ndata: [unclosed\n{{- end }}\n"
	}
	kindless := func(prefix string) string {
		return `{{- if eq (printf "%.1s" .Chart.Version) "` + prefix + `" }}` + "\n---\nmetadata:\n  name: stray\n{{- end }}\n"
	}
	for _, tt := range []struct {
		name, template string
		wantKeys       string
		wantErr        bool
	}{
		{"network manifest garbled only under a probe version", configMap + garbled("0") + "---\n" + nad, "apps/rdma-net", false},
		{"manifest without a network garbled only under a probe version", configMap + garbled("0"), "", false},
		{"garbled under the local version", configMap + garbled("1") + "---\n" + nad, "", true},
		{"network manifest naming no kind only under a probe version", configMap + kindless("0") + "---\n" + nad, "apps/rdma-net", false},
		{"naming no kind under the local version", configMap + kindless("1") + "---\n" + nad, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(tt.template)})
			ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", Chart: "upstream",
				Source: "https://example.invalid/charts", Version: "1.2.3", ManifestFiles: []string{path}}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != tt.wantKeys {
				t.Errorf("networks = %q, want %q", keys, tt.wantKeys)
			}
		})
	}
}

// A templated network manifest that fails under every Flux probe keeps the
// local rendering's networks; the comparison does not run, which is logged.
func TestDiscoverSecondaryNetworks_EveryProbeFails(t *testing.T) {
	t.Parallel()
	// The local render has no release namespace; every probe sets one.
	template := `{{- if .Release.Namespace }}{{ fail "a release namespace is not supported" }}{{- end }}` + "\n" +
		"apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: rdma-net\n  namespace: apps\n" +
		"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	path := "components/custom-nets/manifests/nad.yaml"
	dp := providertest.NewMap(map[string][]byte{path: []byte(template)})
	ref := recipe.ComponentRef{Name: "custom-nets", ManifestFiles: []string{path}}
	local, _, flux, err := networkManifest(context.Background(), dp, ref, path, false, nil)
	if err != nil {
		t.Fatalf("networkManifest() error = %v", err)
	}
	if len(local) == 0 || flux == nil || len(flux) != 0 {
		t.Fatalf("networkManifest() = %d local bytes, flux %v; want a local rendering and an empty, non-nil flux", len(local), flux)
	}
	got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
	if err != nil {
		t.Fatalf("discoverSecondaryNetworks() error = %v", err)
	}
	if keys := strings.Join(networkKeys(got.networks), ","); keys != "apps/rdma-net" {
		t.Errorf("networks = %q, want apps/rdma-net", keys)
	}
}

// A Flux rendering keeps the namespace it was rendered in when an earlier
// probe fails and is left out, for a component that names no namespace.
func TestDiscoverSecondaryNetworks_ProbeNamespaceAfterSkippedProbe(t *testing.T) {
	t.Parallel()
	nad := func(namespaceLine string) string {
		return "apiVersion: k8s.cni.cncf.io/v1\nkind: NetworkAttachmentDefinition\nmetadata:\n  name: rdma-net\n" + namespaceLine +
			"  annotations:\n    k8s.v1.cni.cncf.io/resourceName: example.com/vf\nspec:\n  config: '{\"type\":\"macvlan\"}'\n"
	}
	// The first probe's chart version starts with 0; the local one is 1.2.3.
	guard := `{{- if eq (printf "%.1s" .Chart.Version) "0" }}{{ fail "unsupported chart version" }}{{- end }}` + "\n"
	for _, tt := range []struct {
		name, namespaceLine string
		wantKeys            string
		wantErr             bool
	}{
		// The local render, with no release namespace, names flux-system;
		// Flux leaves the namespace to the release, which the second probe
		// sets to aicr-probe. The first probe, whose namespace is
		// flux-system, fails and is left out.
		{"namespace from the release", "{{- if not .Release.Namespace }}\n  namespace: flux-system\n{{- end }}\n", "", true},
		{"namespace fixed in the manifest", "  namespace: apps\n", "apps/rdma-net", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "components/custom-nets/manifests/nad.yaml"
			dp := providertest.NewMap(map[string][]byte{path: []byte(guard + nad(tt.namespaceLine))})
			ref := recipe.ComponentRef{Name: "custom-nets", Chart: "upstream", Source: "https://example.invalid/charts",
				Version: "1.2.3", ManifestFiles: []string{path}}
			got, err := discoverSecondaryNetworks(context.Background(), dp, []recipe.ComponentRef{ref}, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("discoverSecondaryNetworks() = %v, want an error", networkKeys(got.networks))
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("discoverSecondaryNetworks() error = %v", err)
			}
			if keys := strings.Join(networkKeys(got.networks), ","); keys != tt.wantKeys {
				t.Errorf("networks = %q, want %q", keys, tt.wantKeys)
			}
		})
	}
}

// SecondaryNetworks reports a context that has already ended even when every
// ref is disabled and no derivation runs.
func TestSecondaryNetworksCanceledWithEveryRefDisabled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ref := recipe.ComponentRef{Name: "custom-nets", Namespace: "apps", Overrides: map[string]any{"enabled": false}}
	got, err := SecondaryNetworks(ctx, providertest.NewMap(nil), []recipe.ComponentRef{ref})
	if err == nil {
		t.Fatalf("SecondaryNetworks() = %+v, want an error", got)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
}
