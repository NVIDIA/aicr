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
	"context"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/bundleinfo"
	bundleconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation/deprecationtest"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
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
// compare, the two paths are one manifest. Where a bundle holds one that
// cannot be compared, the pair is listed with the reason, and is one manifest
// unless the alias guard is all that refused it.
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
			releaseName := strings.TrimLeft(path.Base(releasePath), "0123456789-")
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
		// notCompared is part of the reason the pair could not be compared,
		// or empty when it was compared.
		notCompared string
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
			notCompared:  "holds an alias on line 4 that refers to a node containing it",
		},
		{
			name:         "an alias cycle before another document, on both sides",
			from:         map[string]string{earlierFile: aliasCycle + "---\n" + policy},
			to:           map[string]string{currentFile: aliasCycle + "---\n" + policy},
			wantDistinct: true,
			notCompared:  "refers to a node containing it",
		},
		{
			name:         "fan-out past the bound, on one side",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(9, "x")},
			to:           map[string]string{currentFile: policy},
			wantDistinct: true,
			notCompared:  "reaches more than 100000 nodes through the alias on line",
		},
		{
			name:         "fan-out past the bound, on both sides",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(9, "x")},
			to:           map[string]string{currentFile: policy + "---\n" + fanOut(9, "y")},
			wantDistinct: true,
			notCompared:  "reaches more than 100000 nodes",
		},
		{
			name:         "fan-out past the bound across documents",
			from:         map[string]string{earlierFile: policy + "---\n" + fanOut(3, "x") + strings.Repeat("---\nm: *l3\n", 8)},
			to:           map[string]string{currentFile: policy + "---\n" + fanOut(3, "x") + strings.Repeat("---\nm: *l3\n", 8)},
			wantDistinct: true,
			notCompared:  "reaches more than 100000 nodes",
		},
		{
			name:        "an alias cycle two documents before one that is not YAML",
			from:        map[string]string{earlierFile: aliasCycle + "---\n" + policy + "---\nkind: [unclosed\n"},
			to:          map[string]string{currentFile: policy},
			notCompared: "is not YAML",
		},
		{
			name:        "an alias cycle against a rendering that is not YAML",
			from:        map[string]string{earlierFile: policy + "---\n" + aliasCycle},
			to:          map[string]string{currentFile: "kind: [unclosed\n"},
			notCompared: "is not YAML",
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
			name:        "a rendering that is not YAML",
			from:        map[string]string{earlierFile: "kind: [unclosed\n"},
			to:          map[string]string{currentFile: "kind: [unclosed\n"},
			notCompared: "the rendering at " + earlierFile + " in the bundle at ",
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
			name:        "a bundle that rendered both names",
			from:        map[string]string{earlierFile: policy, currentFile: policy},
			to:          map[string]string{currentFile: policy},
			notCompared: "holds the manifest as more than one file, " + earlierFile + " and " + currentFile,
		},
		{
			name: "a bundle that rendered neither",
			from: map[string]string{"data/" + earlier: policy},
			to:   map[string]string{currentFile: policy},
		},
		{
			name: "a release that holds no file of either name",
			from: map[string]string{"010-network-operator-post/templates/other.yaml": policy},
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
			found := checkRenamed(t, from, source, to, target, component, earlier, current, tt.wantDistinct, tt.notCompared)
			// The answer does not depend on which bundle is the source.
			checkRenamed(t, to, target, from, source, component, current, earlier, tt.wantDistinct, tt.notCompared)
			want := current
			if tt.wantDistinct {
				want = earlier
			}
			identity := componentIdentities(source, nil, found.distinct)[component]
			got := append(slices.Clone(identity.ManifestFiles), identity.PreManifestFiles...)
			if len(got) != 1 || got[0] != want {
				t.Errorf("the source manifest compares as %v, want %s", got, want)
			}
		})
	}

	// A rendered manifest that is a symlink is not followed, since what it
	// points at is outside the bundle and proves nothing about it. The
	// rendering the bundle holds cannot be read, so the pair is not compared.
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
		checkRenamed(t, from, source, to, target, "network-operator", earlier, current, false,
			"the rendering at "+currentFile+" in the bundle at "+to+" could not be read")
	})

	// A recipe may spell a manifest path another way, and the entry still
	// names the rename.
	t.Run("a list applied before the chart that spells the earlier path another way", func(t *testing.T) {
		from := build(t, map[string]string{"010-network-operator-pre/templates/" + path.Base(earlier): "kind: [unclosed\n"}, nil)
		to := build(t, map[string]string{"010-network-operator-pre/templates/" + path.Base(current): policy}, nil)
		found := checkRenamed(t, from, lists("network-operator", "./"+earlier, true), to, lists("network-operator", current, true),
			"network-operator", earlier, current, false, "is not YAML")
		if len(found.notCompared) == 1 && found.notCompared[0].Field != "preManifestFiles" {
			t.Errorf("field = %q, want preManifestFiles", found.notCompared[0].Field)
		}
	})

	for _, listed := range []string{earlier, current} {
		t.Run("both recipes list "+path.Base(listed), func(t *testing.T) {
			files := map[string]string{"010-network-operator-post/templates/" + path.Base(listed): "kind: [unclosed\n"}
			both := lists("network-operator", listed, false)
			checkRenamed(t, build(t, files, nil), both, build(t, files, nil), both, "network-operator", listed, listed, false, "")
		})
	}

	t.Run("two manifests that cannot be compared are listed in order", func(t *testing.T) {
		renamed := recipe.RenamedManifests()
		want := slices.Sorted(maps.Keys(renamed))
		if len(want) < 2 {
			t.Fatalf("setup: %d renamed manifests, want at least two", len(want))
		}
		fromFiles, toFiles := map[string]string{}, map[string]string{}
		var source, target recipe.ComponentRef
		source.Name, target.Name = "network-operator", "network-operator"
		for _, name := range want {
			fromFiles["010-network-operator-post/templates/"+path.Base(name)] = "kind: [unclosed\n"
			toFiles["010-network-operator-post/templates/"+path.Base(renamed[name])] = policy
			source.ManifestFiles = append(source.ManifestFiles, name)
			target.ManifestFiles = append(target.ManifestFiles, renamed[name])
		}
		from, to := build(t, fromFiles, nil), build(t, toFiles, nil)
		// Map iteration can come out sorted by chance, so one call would
		// not show that the order holds.
		for range 20 {
			found, err := distinctRenamedManifests(t.Context(),
				from, &RecipeResult{internal: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{source}}},
				to, &RecipeResult{internal: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{target}}})
			if err != nil {
				t.Fatalf("distinctRenamedManifests() error = %v", err)
			}
			got := make([]string, 0, len(want))
			for _, n := range found.notCompared {
				got = append(got, n.From)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("not compared = %v, want %v", got, want)
			}
		}
	})

	t.Run("a bundle that has no record of its releases", func(t *testing.T) {
		from := build(t, map[string]string{earlierFile: policy}, nil)
		to := build(t, map[string]string{currentFile: sitePolicy}, nil)
		if err := os.Remove(filepath.Join(to, bundleinfo.FileName)); err != nil {
			t.Fatalf("setup: %v", err)
		}
		source, target := lists("network-operator", earlier, false), lists("network-operator", current, false)
		checkRenamed(t, from, source, to, target, "network-operator", earlier, current, false, "")
		checkRenamed(t, to, target, from, source, "network-operator", current, earlier, false, "")
	})

	t.Run("a bundle record that cannot be read", func(t *testing.T) {
		from := build(t, map[string]string{earlierFile: policy}, nil)
		to := build(t, map[string]string{currentFile: policy}, nil)
		if err := os.WriteFile(filepath.Join(to, bundleinfo.FileName), []byte("kind: [unclosed\n"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		source := lists("network-operator", earlier, false)
		target := lists("network-operator", current, false)
		checkRenamed(t, from, source, to, target, "network-operator", earlier, current, false,
			bundleinfo.FileName+" in the bundle at "+to+" could not be read")
	})

	// A pair that counts as one manifest is warned about, beside a
	// deprecation notice. One the alias guard refused is reported as changed.
	// The source's release path holds control bytes, which the warning escapes.
	if got := deprecationtest.Entries(t)[uncomparedManifestNotice.Anchor]; got != uncomparedManifestNotice.RemovedIn {
		t.Errorf("the entry at %q is removed in %q, want %q", uncomparedManifestNotice.Anchor, got, uncomparedManifestNotice.RemovedIn)
	}
	for name, tt := range map[string]struct {
		rendering string
		want      bool
	}{
		"a warning for a rendering that is not YAML": {"kind: [unclosed\n", true},
		"no warning for an alias cycle":              {aliasCycle, false},
		"no warning for the same rendering":          {policy, false},
	} {
		t.Run(name, func(t *testing.T) {
			notices, logs := captureOutputNotices(t)
			from := build(t, map[string]string{"\x1b[2K\n/" + earlierFile: tt.rendering}, nil)
			to := build(t, map[string]string{currentFile: policy}, nil)
			_, err := distinctRenamedManifests(t.Context(), from, lists("network-operator", earlier, false),
				to, lists("network-operator", current, false))
			if err != nil {
				t.Fatalf("distinctRenamedManifests() error = %v", err)
			}
			if got := slices.Contains(*notices, uncomparedManifestNotice); got != tt.want {
				t.Errorf("deprecation notice sent = %v, want %v", got, tt.want)
			}
			if !tt.want {
				if logs.String() != "" {
					t.Errorf("logged, want nothing:\n%s", logs.String())
				}
				return
			}
			for _, want := range []string{`"level":"WARN"`, `"component":"\"network-operator\""`, earlier, current,
				`\\x1b[2K\\n/` + earlierFile, "is not YAML"} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("the log does not contain %q:\n%s", want, logs.String())
				}
			}
		})
	}

	t.Run("a context that is done", func(t *testing.T) {
		from := build(t, map[string]string{earlierFile: policy}, nil)
		to := build(t, map[string]string{currentFile: policy}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		source, target := lists("network-operator", earlier, false), lists("network-operator", current, false)
		_, err := embeddedCatalogClient(t, clientDependencies{}).identities(ctx, UpgradeCheckRequest{From: from, To: to}, source, target)
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)

		_, err = renderedManifest(ctx, from, declaredComponents(source), "network-operator", false, earlier, current)
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	})
}

// TestUpgradeCheckFindsTheRenderingEachDeployerWrites covers where each
// deployer writes a manifest. A rendering that cannot be compared is named in
// the report, and fails the run only when the alias guard refused it.
func TestUpgradeCheckFindsTheRenderingEachDeployerWrites(t *testing.T) {
	t.Parallel()
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
	)
	source := FilesystemSource(providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName: []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: example-net\n    displayName: Example Net\n    valueOverrideKeys: [examplenet]\n    helm:\n" +
			"      defaultRepository: https://charts.invalid/synthetic\n      defaultChart: synthetic\n" +
			"      defaultVersion: 1.0.0\n" +
			"  - name: example-policy\n    displayName: Example Policy\n    valueOverrideKeys: [examplepolicy]\n" +
			"    helm:\n      defaultRepository: \"\"\n"),
		current: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: policy\n"),
	}))
	const chart = "  - name: example-net\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
		"    chart: synthetic\n    version: 1.0.0\n    namespace: example-net\n"
	refs := map[string]string{
		"after the chart":  chart + "    manifestFiles:\n      - " + current + "\n",
		"before the chart": chart + "    preManifestFiles:\n      - " + current + "\n",
		"no chart": "  - name: example-policy\n    type: Helm\n    namespace: example-net\n" +
			"    manifestFiles:\n      - " + current + "\n",
	}
	check := func(deployer, ref string) func(*testing.T) {
		return func(t *testing.T) {
			t.Parallel()
			client := clientOn(t, clientDependencies{}, source)
			recipePath := filepath.Join(t.TempDir(), "recipe.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" + ref
			if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
				t.Fatalf("setup: write recipe: %v", err)
			}
			loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
			if err != nil {
				t.Fatalf("setup: LoadRecipe: %v", err)
			}
			to := t.TempDir()
			artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
				Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerType(deployer))),
				OutputDir: to,
			})
			if err != nil || artifact.HasErrors() {
				t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
			}

			from := filepath.Join(t.TempDir(), "from")
			if err = os.CopyFS(from, os.DirFS(to)); err != nil {
				t.Fatalf("setup: copy the bundle: %v", err)
			}
			var rendered string
			for name := range bundleFiles(t, to) {
				// data/ holds the catalog's copy, which is not the rendering.
				if path.Base(name) == path.Base(current) && !strings.HasPrefix(name, "data/") {
					rendered = name
				}
			}
			if rendered == "" {
				t.Fatalf("setup: the bundle holds no %s", path.Base(current))
			}
			if err = os.Rename(filepath.Join(from, rendered), filepath.Join(from, path.Dir(rendered), path.Base(earlier))); err != nil {
				t.Fatalf("setup: rename the rendering: %v", err)
			}
			saved := filepath.Join(from, bundler.RecipeFileName)
			data, err := os.ReadFile(saved)
			if err != nil || !strings.Contains(string(data), current) {
				t.Fatalf("setup: the bundle's recipe does not list %s: %v", current, err)
			}
			if err = os.WriteFile(saved, []byte(strings.ReplaceAll(string(data), current, earlier)), 0o600); err != nil {
				t.Fatalf("setup: write the bundle's recipe: %v", err)
			}

			for content, fails := range map[string]bool{"kind: [unclosed\n": false, aliasCycle: true} {
				if err = os.WriteFile(filepath.Join(to, rendered), []byte(content), 0o600); err != nil {
					t.Fatalf("setup: replace the rendering: %v", err)
				}
				report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: from, To: to})
				if err != nil {
					t.Fatalf("UpgradeCheck: %v", err)
				}
				if report.FailsRun() != fails || len(report.NotCompared) != 1 ||
					!strings.HasPrefix(report.NotCompared[0].Reason, "the rendering at "+rendered) {

					t.Errorf("%q: notCompared = %+v, FailsRun = %v, want %v and one entry that names %s",
						content, report.NotCompared, report.FailsRun(), fails, rendered)
				}
			}
		}
	}
	for _, deployer := range bundleconfig.GetDeployerTypes() {
		for name, ref := range refs {
			t.Run(deployer+"/"+name, check(deployer, ref))
		}
	}
}

// A recipe that names one renamed manifest by both of its paths is refused on
// either side, and the error names the artifact.
func TestUpgradeCheckRefusesAManifestNamedTwice(t *testing.T) {
	t.Parallel()
	client := embeddedCatalogClient(t, clientDependencies{})
	once := clusterRecipe(t, filepath.Join(t.TempDir(), "once.yaml"), map[string]string{"synthetic-net": "1.0.0"})
	twice := clusterRecipe(t, filepath.Join(t.TempDir(), "twice.yaml"), map[string]string{"synthetic-net": "1.0.0"})
	appendFile(t, twice, "    manifestFiles:\n"+
		"      - components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml\n"+
		"      - components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml\n")
	for _, req := range []UpgradeCheckRequest{{From: twice, To: once}, {From: once, To: twice}} {
		_, err := client.UpgradeCheck(t.Context(), req)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "one manifest under its earlier and its current name")
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, twice)
	}
}

// checkRenamed runs distinctRenamedManifests and checks what it found for the
// manifest component lists, by fromPath in source and by toPath in target. A
// non-empty notCompared is part of the reason the pair could not be compared.
func checkRenamed(
	t *testing.T, fromRef string, source *RecipeResult, toRef string, target *RecipeResult,
	component, fromPath, toPath string, wantDistinct bool, notCompared string,
) renamedManifests {

	t.Helper()
	found, err := distinctRenamedManifests(t.Context(), fromRef, source, toRef, target)
	if err != nil {
		t.Fatalf("distinctRenamedManifests() error = %v", err)
	}
	earlier := fromPath
	if _, renamed := recipe.RenamedManifests()[fromPath]; !renamed {
		earlier = toPath
	}
	if got := found.distinct[component][earlier]; got != wantDistinct {
		t.Errorf("distinctRenamedManifests()[%s][%s] = %v, want %v", component, earlier, got, wantDistinct)
	}
	pairs := found.notCompared
	if notCompared == "" {
		if len(pairs) != 0 {
			t.Errorf("not compared = %+v, want none", pairs)
		}
		return found
	}
	if len(pairs) != 1 || pairs[0].Component != component || pairs[0].From != fromPath || pairs[0].To != toPath || !strings.Contains(pairs[0].Reason, notCompared) {
		t.Errorf("not compared = %+v, want %s against %s because of %q", pairs, fromPath, toPath, notCompared)
	}
	return found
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
