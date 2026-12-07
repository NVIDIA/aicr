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

package aicr

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/upgrade"
)

// The projection is the only place either axis can be lost: what it drops, the
// matcher never sees, and a discarded namespace reports a relocation as no
// change whatsoever.
func TestComponentIdentities(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		in          *RecipeResult
		objectNames map[string]map[string]string
		want        map[string]upgrade.Identity
	}{
		{
			name: "nil recipe",
			in:   nil,
			want: nil,
		},
		{
			name: "helm component carries version and namespace",
			in: &RecipeResult{Components: []ComponentRef{
				{Name: "synthetic-alpha", Kind: "Helm", Version: "1.2.0", Namespace: "synthetic-ns"},
			}},
			want: map[string]upgrade.Identity{
				"synthetic-alpha": {Version: "1.2.0", Namespace: "synthetic-ns", Type: "Helm"},
			},
		},
		{
			name: "kustomize component falls back to its tag",
			in: &RecipeResult{Components: []ComponentRef{
				{Name: "synthetic-kustomize", Kind: "Kustomize", Tag: "v1.0.0", Namespace: "synthetic-ns"},
			}},
			want: map[string]upgrade.Identity{
				"synthetic-kustomize": {Version: "v1.0.0", Namespace: "synthetic-ns", Type: "Kustomize"},
			},
		},
		{
			name: "chart and source are carried",
			in: &RecipeResult{Components: []ComponentRef{
				{Name: "synthetic-alpha", Kind: "Helm", Version: "1.2.0", Chart: "alpha", Source: "https://charts.example"},
			}},
			want: map[string]upgrade.Identity{
				"synthetic-alpha": {Version: "1.2.0", Chart: "alpha", Source: "https://charts.example", Type: "Helm"},
			},
		},
		{
			name: "path and manifest lists come from the resolved recipe",
			in: &RecipeResult{
				Components: []ComponentRef{{Name: "synthetic-kustomize", Kind: "Kustomize", Tag: "v1.0.0"}},
				internal: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
					Name: "synthetic-kustomize", Path: "deploy/prod", ManifestFiles: []string{"a.yaml"},
					PreManifestFiles: []string{"pre.yaml"},
				}}},
			},
			want: map[string]upgrade.Identity{
				"synthetic-kustomize": {
					Version: "v1.0.0", Type: "Kustomize", Path: "deploy/prod", ManifestFiles: []string{"a.yaml"},
					PreManifestFiles: []string{"pre.yaml"},
				},
			},
		},
		{
			name: "an unversioned component is carried, not dropped",
			in: &RecipeResult{Components: []ComponentRef{
				{Name: "synthetic-unpinned", Kind: "Helm", Namespace: "synthetic-ns"},
			}},
			want: map[string]upgrade.Identity{
				"synthetic-unpinned": {Namespace: "synthetic-ns", Type: "Helm"},
			},
		},
		{
			name: "object names attach to the component that pins them",
			in: &RecipeResult{Components: []ComponentRef{
				{Name: "synthetic-alpha", Kind: "Helm", Version: "1.2.0", Namespace: "synthetic-ns"},
				{Name: "synthetic-beta", Kind: "Helm", Version: "2.0.0", Namespace: "synthetic-ns"},
			}},
			objectNames: map[string]map[string]string{
				"synthetic-alpha": {"fullnameOverride": "alpha"},
			},
			want: map[string]upgrade.Identity{
				"synthetic-alpha": {
					Version:     "1.2.0",
					Namespace:   "synthetic-ns",
					Type:        "Helm",
					ObjectNames: map[string]string{"fullnameOverride": "alpha"},
				},
				"synthetic-beta": {Version: "2.0.0", Namespace: "synthetic-ns", Type: "Helm"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := componentIdentities(tt.in, tt.objectNames, nil)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("componentIdentities() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// A renamed manifest compares as one manifest unless a bundle keeps a site's
// copy of it that the other bundle does not hold byte for byte.
func TestDistinctRenamedManifests(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
	)
	bundle := func(t *testing.T, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, bundler.RecipeFileName), []byte("kind: RecipeResult\n"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		for name, content := range files {
			target := filepath.Join(dir, "data", filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
				t.Fatalf("setup: %v", err)
			}
		}
		return dir
	}
	recipeFile := func(t *testing.T) string {
		t.Helper()
		name := filepath.Join(t.TempDir(), "recipe.yaml")
		if err := os.WriteFile(name, []byte("kind: RecipeResult\n"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		return name
	}

	tests := []struct {
		name         string
		from, to     func(t *testing.T) string
		wantDistinct bool
	}{
		{
			name: "stock manifest in both bundles",
			from: func(t *testing.T) string { return bundle(t, nil) },
			to:   func(t *testing.T) string { return bundle(t, nil) },
		},
		{
			name: "recipe files",
			from: recipeFile,
			to:   recipeFile,
		},
		{
			name: "the same site manifest under each name",
			from: func(t *testing.T) string { return bundle(t, map[string]string{earlier: "policy: v1\n"}) },
			to:   func(t *testing.T) string { return bundle(t, map[string]string{current: "policy: v1\n"}) },
		},
		{
			name:         "a different site manifest under each name",
			from:         func(t *testing.T) string { return bundle(t, map[string]string{earlier: "policy: v1\n"}) },
			to:           func(t *testing.T) string { return bundle(t, map[string]string{current: "policy: v2\n"}) },
			wantDistinct: true,
		},
		{
			name:         "a site manifest only in the source bundle",
			from:         func(t *testing.T) string { return bundle(t, map[string]string{earlier: "policy: v1\n"}) },
			to:           func(t *testing.T) string { return bundle(t, nil) },
			wantDistinct: true,
		},
		{
			name:         "a site manifest against a recipe file",
			from:         func(t *testing.T) string { return bundle(t, map[string]string{earlier: "policy: v1\n"}) },
			to:           recipeFile,
			wantDistinct: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			distinct := distinctRenamedManifests(tt.from(t), tt.to(t))
			if distinct[earlier] != tt.wantDistinct {
				t.Errorf("distinctRenamedManifests()[%s] = %v, want %v", earlier, distinct[earlier], tt.wantDistinct)
			}
			got := recipe.CurrentManifestPaths([]string{earlier}, distinct)
			want := current
			if tt.wantDistinct {
				want = earlier
			}
			if got[0] != want {
				t.Errorf("the source manifest compares as %s, want %s", got[0], want)
			}
		})
	}
}
