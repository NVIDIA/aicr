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

// A renamed manifest compares as one manifest unless two bundles show it is
// not: both hold it rendered, and the renderings are not the same YAML.
// Comments are not data; everything else is. Where there is no rendering to
// compare, the two paths are one manifest.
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

	// lists returns a recipe that lists the manifest, by path, under
	// component.
	lists := func(component, path string) *RecipeResult {
		return &RecipeResult{
			Components: []ComponentRef{{Name: component}},
			internal: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
				Name: component, ManifestFiles: []string{path},
			}}},
		}
	}

	tests := []struct {
		name         string
		from, to     map[string]string
		component    string // the component that lists the manifest; network-operator when empty
		wantDistinct bool
	}{
		{
			// A recipe may list the manifest under any component. The
			// rendering is in that component's release, not in the one
			// the manifest's catalog path is named for.
			name:         "a site component lists the manifest, and its rendering changed",
			component:    "site-network",
			from:         map[string]string{"016-site-network/templates/nic-cluster-policy-nvke-vr200.yaml": policy},
			to:           map[string]string{"016-site-network/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": sitePolicy},
			wantDistinct: true,
		},
		{
			name:      "a site component lists the manifest, unchanged",
			component: "site-network",
			from:      map[string]string{"016-site-network/templates/nic-cluster-policy-nvke-vr200.yaml": policy},
			to:        map[string]string{"016-site-network/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": policy},
		},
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
			name: "comments reworded, added and dropped",
			from: map[string]string{earlierFile: "# First wording.\n" + policy + "# A trailing note.\n"},
			to:   map[string]string{currentFile: "# Second wording.\n\n" + policy},
		},
		{
			// A line that starts with "#" inside a script is data, also
			// when all that changed in it is the accelerator name.
			name:         "a script line that names the accelerator",
			from:         map[string]string{earlierFile: policy + "data:\n  setup.sh: |\n    echo done\n    # VR200 nodes\n"},
			to:           map[string]string{currentFile: policy + "data:\n  setup.sh: |\n    echo done\n    # Vera Rubin NVL72 nodes\n"},
			wantDistinct: true,
		},
		{
			// Two spellings of one instant are two strings to whatever
			// reads the manifest as text.
			name:         "a date spelled two ways",
			from:         map[string]string{earlierFile: policy + "released: 2026-01-02\n"},
			to:           map[string]string{currentFile: policy + "released: 2026-01-02T00:00:00Z\n"},
			wantDistinct: true,
		},
		{
			name:         "a number against the same text as a string",
			from:         map[string]string{earlierFile: policy + "replicas: 1\n"},
			to:           map[string]string{currentFile: policy + "replicas: \"1\"\n"},
			wantDistinct: true,
		},
		{
			name: "the same string in single and in double quotes",
			from: map[string]string{earlierFile: policy + "name: 'policy'\n"},
			to:   map[string]string{currentFile: policy + "name: \"policy\"\n"},
		},
		{
			// Quoted, the key is the string "on". Plain, it is true to a
			// reader that follows YAML 1.1.
			name:         "a key quoted on one side and plain on the other",
			from:         map[string]string{earlierFile: policy + "data:\n  \"on\": x\n"},
			to:           map[string]string{currentFile: policy + "data:\n  on: x\n"},
			wantDistinct: true,
		},
		{
			name:         "a value tagged as a string on one side only",
			from:         map[string]string{earlierFile: policy + "feature: !!str on\n"},
			to:           map[string]string{currentFile: policy + "feature: on\n"},
			wantDistinct: true,
		},
		{
			// The order of a mapping's keys is layout, not data.
			name: "the keys of a mapping in another order",
			from: map[string]string{earlierFile: policy + "metadata:\n  annotations:\n    a: one\n    b: two\n"},
			to:   map[string]string{currentFile: policy + "metadata:\n  annotations:\n    b: two\n    a: one\n"},
		},
		{
			name:         "the items of a sequence in another order",
			from:         map[string]string{earlierFile: policy + "items:\n  - one\n  - two\n"},
			to:           map[string]string{currentFile: policy + "items:\n  - two\n  - one\n"},
			wantDistinct: true,
		},
		{
			name:         "a repeated key",
			from:         map[string]string{earlierFile: policy + "a: one\na: one\n"},
			to:           map[string]string{currentFile: policy + "a: one\na: one\n"},
			wantDistinct: true,
		},
		{
			// Another release may render a file of the same name. The
			// manifest is found in its own component's release, so the
			// change to it is still seen.
			name: "another release renders a file of the same name",
			from: map[string]string{
				earlierFile: policy,
				"020-other-release/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to:           map[string]string{currentFile: sitePolicy},
			wantDistinct: true,
		},
		{
			// A release whose name only contains the component's is
			// another release too.
			name: "a release named for the component with a prefix renders the same file",
			from: map[string]string{
				earlierFile: policy,
				"020-site-network-operator/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to:           map[string]string{currentFile: sitePolicy},
			wantDistinct: true,
		},
		{
			name:         "the manifests applied before the chart",
			from:         map[string]string{"009-network-operator-pre/templates/nic-cluster-policy-nvke-vr200.yaml": policy},
			to:           map[string]string{"network-operator-pre/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": sitePolicy},
			wantDistinct: true,
		},
		{
			name:         "a second document on one side",
			from:         map[string]string{earlierFile: policy},
			to:           map[string]string{currentFile: policy + "---\nkind: ConfigMap\n"},
			wantDistinct: true,
		},
		{
			name: "a rendering that is not YAML",
			from: map[string]string{earlierFile: "kind: [unclosed\n"},
			to:   map[string]string{currentFile: "kind: [unclosed\n"},
		},
		{
			name:         "a value that carries the earlier name",
			from:         map[string]string{earlierFile: policy + "name: policy-vr200\n"},
			to:           map[string]string{currentFile: policy + "name: policy-vera-rubin-nvl72\n"},
			wantDistinct: true,
		},
		{
			// A deployer that ships the template renders it later, from
			// values held elsewhere, so there is no rendering to compare.
			name: "a manifest left as a template",
			from: map[string]string{earlierFile: "metadata:\n  name: {{ with .Template }}{{ base .Name }}{{ end }}\n"},
			to:   map[string]string{currentFile: "metadata:\n  name: {{ with .Template }}{{ base .Name }}{{ end }}\n"},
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
			name: "a bundle that rendered both names",
			from: map[string]string{earlierFile: policy, currentFile: policy},
			to:   map[string]string{currentFile: policy},
		},
		{
			name: "a bundle that rendered neither",
			from: map[string]string{"data/" + earlier: policy},
			to:   map[string]string{currentFile: policy},
		},
		{
			name: "a recipe file as the source",
			from: nil,
			to:   map[string]string{currentFile: policy},
		},
		{
			name: "a recipe file as the target",
			from: map[string]string{earlierFile: policy},
			to:   nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			component := tt.component
			if component == "" {
				component = "network-operator"
			}
			from, to := build(t, tt.from), build(t, tt.to)
			source := lists(component, earlier)
			distinct := distinctRenamedManifests(t.Context(), from, source, to)
			if distinct[component][earlier] != tt.wantDistinct {
				t.Errorf("distinctRenamedManifests()[%s][%s] = %v, want %v", component, earlier, distinct[component][earlier], tt.wantDistinct)
			}
			// The answer does not depend on which bundle is the source.
			reversed := distinctRenamedManifests(t.Context(), to, lists(component, current), from)
			if reversed[component][earlier] != tt.wantDistinct {
				t.Errorf("reversed: distinctRenamedManifests()[%s][%s] = %v, want %v", component, earlier, reversed[component][earlier], tt.wantDistinct)
			}
			want := current
			if tt.wantDistinct {
				want = earlier
			}
			got := componentIdentities(source, nil, distinct)[component].ManifestFiles
			if len(got) != 1 || got[0] != want {
				t.Errorf("the source manifest compares as %v, want %s", got, want)
			}
		})
	}
}
