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

// A renamed manifest compares as one manifest only on proof: both artifacts
// are bundles, each rendered it once, and the renderings agree apart from
// comments.
func TestDistinctRenamedManifests(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"

		earlierFile = "010-network-operator-post/templates/nic-cluster-policy-nvke-vr200.yaml"
		currentFile = "010-network-operator-post/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"

		policy     = "kind: NicClusterPolicy\nspec: {}\n"
		sitePolicy = policy + "---\nkind: ConfigMap\n"
	)
	// A bundle directory holding files, or a recipe file when files is nil.
	build := func(t *testing.T, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		ref := filepath.Join(dir, bundler.RecipeFileName)
		if err := os.WriteFile(ref, []byte("kind: RecipeResult\n"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if files == nil {
			return ref
		}
		for name, content := range files {
			target := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
				t.Fatalf("setup: %v", err)
			}
		}
		return dir
	}

	tests := []struct {
		name         string
		from, to     map[string]string
		wantDistinct bool
	}{
		{
			name: "the same rendering under each name, comments reworded",
			from: map[string]string{earlierFile: "# Policy for NVKE VR200, see nvke-vr200.yaml.\n" + policy},
			to:   map[string]string{currentFile: "# Policy for NVKE Vera Rubin NVL72, see nvke-vera-rubin-nvl72.yaml.\n" + policy},
		},
		{
			name: "a deployer that renders under the whole catalog path",
			from: map[string]string{"network-operator-post/templates/" + earlier: policy},
			to:   map[string]string{"network-operator-post/templates/" + current: policy},
		},
		{
			// A line that starts with "#" inside a block scalar is data.
			name:         "a script in a block scalar that differs in its first line",
			from:         map[string]string{earlierFile: policy + "data:\n  setup.sh: |\n    #!/bin/sh\n    exit 0\n"},
			to:           map[string]string{currentFile: policy + "data:\n  setup.sh: |\n    #!/bin/sh -e\n    exit 0\n"},
			wantDistinct: true,
		},
		{
			name:         "a comment reworded in any other way",
			from:         map[string]string{earlierFile: "# Policy, first wording.\n" + policy},
			to:           map[string]string{currentFile: "# Policy, second wording.\n" + policy},
			wantDistinct: true,
		},
		{
			name:         "a comment added",
			from:         map[string]string{earlierFile: policy},
			to:           map[string]string{currentFile: "# A note.\n" + policy},
			wantDistinct: true,
		},
		{
			name:         "a value that carries the earlier name",
			from:         map[string]string{earlierFile: policy + "name: policy-vr200\n"},
			to:           map[string]string{currentFile: policy + "name: policy-vera-rubin-nvl72\n"},
			wantDistinct: true,
		},
		{
			// A deployer that ships the template renders it later, from
			// its file name and from values held elsewhere.
			name:         "a manifest left as a template",
			from:         map[string]string{earlierFile: "metadata:\n  name: {{ with .Template }}{{ base .Name }}{{ end }}\n"},
			to:           map[string]string{currentFile: "metadata:\n  name: {{ with .Template }}{{ base .Name }}{{ end }}\n"},
			wantDistinct: true,
		},
		{
			name:         "a script whose block scalar header carries a comment",
			from:         map[string]string{earlierFile: policy + "data:\n  setup.sh: | # init script\n    #!/bin/sh\n"},
			to:           map[string]string{currentFile: policy + "data:\n  setup.sh: | # init script\n    #!/bin/sh -e\n"},
			wantDistinct: true,
		},
		{
			name:         "a site's manifest on one side",
			from:         map[string]string{earlierFile: sitePolicy},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			// The inputs a bundle archived do not say what it rendered: a
			// catalog image leaves none, and an archived file may be unused.
			name:         "the same archived site file, different renderings",
			from:         map[string]string{earlierFile: policy, "data/" + current: sitePolicy},
			to:           map[string]string{currentFile: sitePolicy, "data/" + current: sitePolicy},
			wantDistinct: true,
		},
		{
			name:         "a bundle that rendered both names",
			from:         map[string]string{earlierFile: policy, currentFile: policy},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			name:         "a bundle that rendered neither",
			from:         map[string]string{"data/" + earlier: policy},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			name:         "a recipe file as the source",
			from:         nil,
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			name:         "a recipe file as the target",
			from:         map[string]string{earlierFile: policy},
			to:           nil,
			wantDistinct: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			distinct := distinctRenamedManifests(t.Context(), build(t, tt.from), build(t, tt.to))
			if distinct[earlier] != tt.wantDistinct {
				t.Errorf("distinctRenamedManifests()[%s] = %v, want %v", earlier, distinct[earlier], tt.wantDistinct)
			}
			source := &RecipeResult{
				Components: []ComponentRef{{Name: "network-operator"}},
				internal: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
					Name: "network-operator", ManifestFiles: []string{earlier},
				}}},
			}
			want := current
			if tt.wantDistinct {
				want = earlier
			}
			got := componentIdentities(source, nil, distinct)["network-operator"].ManifestFiles
			if len(got) != 1 || got[0] != want {
				t.Errorf("the source manifest compares as %v, want %s", got, want)
			}
		})
	}
}
