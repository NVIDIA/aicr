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
	"testing"

	"aicr.run/pkg/recipe"
)

// TestDeclaresRDMAFabric proves the gate engages only when the
// network-operator ComponentRef declares the AKS NicClusterPolicy manifest, and
// discriminates it from near-miss / OCP / non-fabric manifests.
func TestDeclaresRDMAFabric(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		manifestFiles []string
		want          bool
	}{
		{
			name:          "AKS nic-cluster-policy manifest present",
			manifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-aks.yaml"},
			want:          true,
		},
		{
			name: "marker present among several manifests",
			manifestFiles: []string{
				"components/network-operator/manifests/talos-namespace.yaml",
				"components/network-operator/manifests/nic-cluster-policy-aks.yaml",
				"components/network-operator/manifests/nvidia-peermem-reloader.yaml",
			},
			want: true,
		},
		{
			// Helm deploys nothing from a partial, so a partial named like a
			// policy declares no fabric.
			name:          "partial named like a nic-cluster-policy does not match",
			manifestFiles: []string{"components/network-operator/manifests/_nic-cluster-policy.yaml"},
			want:          false,
		},
		{
			name:          "OCP nicclusterpolicy (no hyphens) does not match",
			manifestFiles: []string{"components/network-operator-ocp/manifests/nicclusterpolicy.yaml"},
			want:          false,
		},
		{
			name:          "near-miss cluster-policy without nic- prefix does not match",
			manifestFiles: []string{"components/somewhere/manifests/cluster-policy.yaml"},
			want:          false,
		},
		{
			name:          "talos namespace-only ref (no fabric)",
			manifestFiles: []string{"components/network-operator/manifests/talos-namespace.yaml"},
			want:          false,
		},
		{
			name:          "no manifests",
			manifestFiles: nil,
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ref := recipe.ComponentRef{Name: "network-operator", ManifestFiles: tt.manifestFiles}
			if got := DeclaresRDMAFabric(ref); got != tt.want {
				t.Fatalf("DeclaresRDMAFabric(%v) = %v, want %v", tt.manifestFiles, got, tt.want)
			}
		})
	}
}

func TestValidatorEntryCheck(t *testing.T) {
	tests := []struct {
		name  string
		entry ValidatorEntry
		want  string
	}{
		{"stock entry", ValidatorEntry{Name: "expected-resources", Args: []string{"expected-resources"}}, "expected-resources"},
		{"entry named otherwise", ValidatorEntry{Name: "site-resources", Args: []string{"expected-resources"}}, "expected-resources"},
		{"no arguments", ValidatorEntry{Name: "custom"}, "custom"},
		{"empty first argument", ValidatorEntry{Name: "custom", Args: []string{""}}, "custom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.entry.Check(); got != tt.want {
				t.Errorf("Check() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeploysObjects(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"components/x/manifests/nad.yaml":       true,
		"components/x/manifests/NOTES.txt":      false,
		"components/x/manifests/_helpers.tpl":   false,
		"components/x/manifests/_fragment.yaml": false,
		"components/x/_dir/nad.yaml":            true,
		"nad.yaml":                              true,
		"_nad.yaml":                             false,
	} {
		if got := DeploysObjects(path); got != want {
			t.Errorf("DeploysObjects(%q) = %v, want %v", path, got, want)
		}
	}
}
