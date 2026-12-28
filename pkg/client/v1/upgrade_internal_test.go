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
	"slices"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/upgrade"
	"aicr.run/pkg/yamlalias/yamlaliastest"
	"gopkg.in/yaml.v3"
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
	// build makes a bundle directory holding files, with the record of its
	// releases a bundle carries, or a recipe file when files is nil. A
	// release is recorded for each directory that holds templates: named
	// for the directory without its order prefix, and owned by the
	// component that name stands for, or by owners[name] when given.
	build := func(t *testing.T, files map[string]string, owners map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		ref := filepath.Join(dir, bundler.RecipeFileName)
		if err := os.WriteFile(ref, []byte("kind: RecipeResult\n"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if files == nil {
			return ref
		}
		recorded := map[string]bool{}
		var releases []bundleinfo.Release
		for name, content := range files {
			target := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
				t.Fatalf("setup: %v", err)
			}
			releasePath, _, isTemplate := strings.Cut(name, "/templates/")
			if !isTemplate || recorded[releasePath] {
				continue
			}
			recorded[releasePath] = true
			releaseName := strings.TrimLeft(releasePath, "0123456789-")
			component, owned := owners[releaseName]
			if !owned {
				component = strings.TrimSuffix(strings.TrimSuffix(releaseName, "-post"), "-pre")
			}
			releases = append(releases, bundleinfo.Release{Name: releaseName, Component: component, Path: releasePath})
		}
		info := &bundleinfo.BundleInfo{
			APIVersion: header.StableGroupVersion,
			Kind:       string(header.KindBundleInfo),
			Build: bundleinfo.Build{
				Deployer: "helm",
				Recipe: bundleinfo.Recipe{
					Path:   bundler.RecipeFileName,
					Digest: "sha256:3b1f8c2ad9e7546102bb8f4c7d0e9a1358cc4f6b2e8d70a94f1c5b3e6d820947",
				},
			},
			Layout: bundleinfo.Layout{Entrypoint: "deploy.sh", Releases: releases},
		}
		if _, err := bundleinfo.Write(t.Context(), dir, info); err != nil {
			t.Fatalf("setup: write bundle info: %v", err)
		}
		return dir
	}

	// lists returns a recipe that lists the manifest, by path, under
	// component: to apply before the chart when pre is set, after it
	// otherwise.
	lists := func(component, path string, pre bool, alsoDeclares ...string) *RecipeResult {
		ref := recipe.ComponentRef{Name: component, ManifestFiles: []string{path}}
		if pre {
			ref = recipe.ComponentRef{Name: component, PreManifestFiles: []string{path}}
		}
		refs := make([]recipe.ComponentRef, 0, 1+len(alsoDeclares))
		refs = append(refs, ref)
		for _, name := range alsoDeclares {
			refs = append(refs, recipe.ComponentRef{Name: name})
		}
		return &RecipeResult{
			Components: []ComponentRef{{Name: component}},
			internal:   &recipe.RecipeResult{ComponentRefs: refs},
		}
	}

	tests := []struct {
		name      string
		from, to  map[string]string
		component string // the component that lists the manifest; network-operator when empty
		// owners names the component of a release that is not the one its
		// name stands for.
		owners map[string]string
		// pre lists the manifest to apply before the chart.
		pre bool
		// alsoDeclares names other components the source recipe declares,
		// and targetDeclares those the target recipe declares.
		alsoDeclares   []string
		targetDeclares []string
		wantDistinct   bool
	}{
		{
			// A file of the same name in the release applied before the
			// chart is another manifest. The one the recipe lists is in
			// the release applied after it, and its change is seen.
			name: "the release applied before the chart holds a file of the same name",
			from: map[string]string{
				earlierFile: policy,
				"009-network-operator-pre/templates/nic-cluster-policy-nvke-vr200.yaml": "kind: ConfigMap\n",
			},
			to: map[string]string{
				currentFile: sitePolicy,
				"009-network-operator-pre/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": "kind: ConfigMap\n",
			},
			wantDistinct: true,
		},
		{
			// Two components of a site's own, one named like the other's
			// "-post" release. Each release is its own component's.
			name:           "another component is named like this one's post release",
			component:      "site-rail",
			alsoDeclares:   []string{"site-rail-post"},
			targetDeclares: []string{"site-rail-post"},
			owners:         map[string]string{"site-rail-post": "site-rail-post"},
			from: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vr200.yaml":      policy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml":      sitePolicy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": policy,
			},
			wantDistinct: true,
		},
		{
			// Two components of a site's own, one named like the other's
			// "-post" release. Each release is its own component's.
			// Some deployers record both releases under the first
			// component. The recipe declares the second one, so its
			// release is not an injected one of the first.
			name:           "the same, with both releases recorded under one component",
			component:      "site-rail",
			alsoDeclares:   []string{"site-rail-post"},
			targetDeclares: []string{"site-rail-post"},
			owners:         map[string]string{"site-rail-post": "site-rail"},
			from: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vr200.yaml":      policy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml":      sitePolicy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": policy,
			},
			wantDistinct: true,
		},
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
			name: "one anchor used twice",
			from: map[string]string{earlierFile: policy + sharedAnchor},
			to:   map[string]string{currentFile: policy + sharedAnchor},
		},
		{
			name:         "a difference under a shared anchor",
			from:         map[string]string{earlierFile: policy + sharedAnchor},
			to:           map[string]string{currentFile: policy + strings.Replace(sharedAnchor, "x: 1", "x: 2", 1)},
			wantDistinct: true,
		},
		{
			name:         "a difference after aliases to an earlier document",
			from:         map[string]string{earlierFile: policy + sharedAnchor + "---\nd: *a\n---\ne: *a\n"},
			to:           map[string]string{currentFile: policy + sharedAnchor + "---\nd: *a\n---\ne: *a\nf: 1\n"},
			wantDistinct: true,
		},
		{
			name:         "a difference under fan-out within the bound",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(3, "x")},
			to:           map[string]string{currentFile: policy + "---\n" + fanOut(3, "y")},
			wantDistinct: true,
		},
		// A rendering with an alias cycle, or with fan-out past the bound,
		// cannot be compared, so it counts as a change.
		{
			name:         "an alias cycle, on one side",
			from:         map[string]string{earlierFile: policy + "---\n" + aliasCycle},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			name:         "an alias cycle, on both sides",
			from:         map[string]string{earlierFile: policy + "---\n" + aliasCycle},
			to:           map[string]string{currentFile: policy + "---\n" + aliasCycle},
			wantDistinct: true,
		},
		{
			name:         "fan-out past the bound, on one side",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(9, "x")},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
		},
		{
			name:         "fan-out past the bound, on both sides",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(9, "x")},
			to:           map[string]string{currentFile: policy + "---\n" + fanOut(9, "y")},
			wantDistinct: true,
		},
		{
			name:         "fan-out past the bound across documents",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(3, "x") + strings.Repeat("---\nm: *l3\n", 8)},
			to:           map[string]string{currentFile: policy + "---\n" + fanOut(3, "x") + strings.Repeat("---\nm: *l3\n", 8)},
			wantDistinct: true,
		},
		{
			name: "an alias cycle before a document that is not YAML",
			from: map[string]string{earlierFile: policy + "---\n" + aliasCycle + "---\nkind: [unclosed\n"},
			to:   map[string]string{currentFile: policy},
		},
		{
			name: "an alias cycle against a recipe file",
			from: map[string]string{earlierFile: policy + "---\n" + aliasCycle},
			to:   nil,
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
			pre:          true,
			from:         map[string]string{"009-network-operator-pre/templates/nic-cluster-policy-nvke-vr200.yaml": policy},
			to:           map[string]string{"network-operator-pre/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": sitePolicy},
			wantDistinct: true,
		},
		{
			// The second component's own release changed. A deployer that
			// records both releases under the first component must not
			// keep it from being found.
			name:           "a component named like another's post release changed",
			component:      "site-rail-post",
			alsoDeclares:   []string{"site-rail"},
			targetDeclares: []string{"site-rail"},
			owners:         map[string]string{"site-rail-post": "site-rail"},
			from: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vr200.yaml":      policy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml":      policy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": sitePolicy,
			},
			wantDistinct: true,
		},
		{
			// The target adds a component named like the first one's post
			// release. Each bundle is read with its own recipe, so the
			// first component, unchanged, is not reported.
			name:           "the target adds a component named like this one's post release",
			component:      "site-rail",
			targetDeclares: []string{"site-rail-post"},
			owners:         map[string]string{"site-rail-post": "site-rail"},
			from: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vr200.yaml": policy,
			},
			to: map[string]string{
				"016-site-rail/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml":      policy,
				"017-site-rail-post/templates/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml": sitePolicy,
			},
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
			from, to := build(t, tt.from, tt.owners), build(t, tt.to, tt.owners)
			source := lists(component, earlier, tt.pre, tt.alsoDeclares...)
			target := lists(component, current, tt.pre, tt.targetDeclares...)
			distinct := distinctRenamedManifests(t.Context(), from, source, to, target)
			if distinct[component][earlier] != tt.wantDistinct {
				t.Errorf("distinctRenamedManifests()[%s][%s] = %v, want %v", component, earlier, distinct[component][earlier], tt.wantDistinct)
			}
			// The answer does not depend on which bundle is the source.
			reversed := distinctRenamedManifests(t.Context(), to, target, from, source)
			if reversed[component][earlier] != tt.wantDistinct {
				t.Errorf("reversed: distinctRenamedManifests()[%s][%s] = %v, want %v", component, earlier, reversed[component][earlier], tt.wantDistinct)
			}
			want := current
			if tt.wantDistinct {
				want = earlier
			}
			identity := componentIdentities(source, nil, distinct)[component]
			got := append(slices.Clone(identity.ManifestFiles), identity.PreManifestFiles...)
			if len(got) != 1 || got[0] != want {
				t.Errorf("the source manifest compares as %v, want %s", got, want)
			}
		})
	}

	// A rendered manifest that is a symlink is not followed: what it
	// points at is outside the bundle, and proves nothing about it.
	t.Run("a rendered manifest that is a symlink out of the bundle", func(t *testing.T) {
		from := build(t, map[string]string{earlierFile: policy}, nil)
		to := build(t, map[string]string{"010-network-operator-post/templates/other.yaml": policy}, nil)
		outside := filepath.Join(t.TempDir(), "elsewhere.yaml")
		if err := os.WriteFile(outside, []byte(sitePolicy), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(to, filepath.FromSlash(currentFile))); err != nil {
			t.Fatalf("setup: %v", err)
		}
		source := lists("network-operator", earlier, false)
		target := lists("network-operator", current, false)
		if distinct := distinctRenamedManifests(t.Context(), from, source, to, target); distinct["network-operator"][earlier] {
			t.Error("a file outside the bundle was read through a symlink and compared")
		}
	})
}

// aliasCycle holds an alias that refers to the mapping it is in, which
// yaml.v3 parses into a node containing itself.
const aliasCycle = "a: &a {b: *a}\n"

const sharedAnchor = "a: &a {x: 1}\nb: *a\nc: *a\n"

// fanOut returns a fan-out of ten aliases a level, with anchors l0 to
// l<depth> and leaf the scalar of l0.
func fanOut(depth int, leaf string) string {
	return yamlaliastest.FanOut{Width: 10, Levels: depth, Name: "l", Scalar: leaf}.String()
}

// flatMapping returns a mapping of n string keys with no values.
func flatMapping(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("k" + strconv.Itoa(i) + ":\n")
	}
	return b.String()
}

func TestSameYAML(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "one anchor used twice", a: sharedAnchor, b: sharedAnchor, want: true},
		{name: "a difference under a shared anchor", a: sharedAnchor, b: strings.Replace(sharedAnchor, "x: 1", "x: 2", 1)},
		{name: "fan-out within the bound", a: fanOut(3, "x"), b: fanOut(3, "x"), want: true},
		{name: "a difference under fan-out within the bound", a: fanOut(3, "x"), b: fanOut(3, "y")},
		{name: "a key that the other side does not have", a: "{a: 1, b: 2}", b: "{a: 1, c: 2}"},
		{
			name: "two alias keys with one name and different targets",
			a:    "{k: &m x, *m : 1, l: &m y, *m : 2}",
			b:    "{k: &m x, *m : 1, l: &m y, *m : 2}",
			want: true,
		},
		// Matching every key of one side with every key of the other would take
		// minutes at this size.
		{name: "many keys", a: flatMapping(100_000), b: flatMapping(100_000), want: true},
		// A node that holds an alias cycle, or fan-out past the bound, is the
		// same as no other.
		{name: "an alias cycle", a: aliasCycle, b: aliasCycle},
		{name: "fan-out past the bound", a: fanOut(9, "x"), b: fanOut(9, "x")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var a, b yaml.Node
			if err := yaml.Unmarshal([]byte(tt.a), &a); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if err := yaml.Unmarshal([]byte(tt.b), &b); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if got := sameYAML(&a, &b); got != tt.want {
				t.Errorf("sameYAML() = %v, want %v", got, tt.want)
			}
		})
	}
}
