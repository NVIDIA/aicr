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

package mirror

import (
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

const renderedPath = "components/op/manifests/op.yaml"

// podManifest returns a Pod named p whose container has the given fields.
func podManifest(container string) string {
	return "apiVersion: v1\nkind: Pod\nmetadata:\n  name: p\nspec:\n  containers:\n  - " + container + "\n"
}

func TestDiscover_RenderedManifests(t *testing.T) {
	const (
		image  = "example.com/op/server:v1"
		doca   = "nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0"
		policy = "apiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\nmetadata:\n  name: p\nspec:\n  ofedDriver:\n" +
			"    image: doca-driver\n    repository: nvcr.io/nvidia/mellanox\n"
		off = "example.com/op/off:v1"
	)
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "nvcr.io/nvidia/mellanox/doca-driver@" + digest
	podUse := []ImageUse{{Source: SourceManifest, ImageUse: bom.ImageUse{Kind: "Pod", Name: "p"}}}
	driverUse := []ImageUse{{Source: SourceDriver}}
	tests := []struct {
		name       string
		manifest   string
		want       map[string][]ImageUse
		wantWarn   string // substring of the one warning, none when empty
		wantNotice bool   // that v2.0.0 refuses the manifest
		wantMsg    string // substring of the ErrCodeInvalidRequest error, none when empty
	}{
		{name: "images a value supplies in an image field, args and env",
			manifest: podManifest("image: '{{ .Values.op.image }}'\n    args: ['--sidecar={{ .Values.op.sidecar }}']\n" +
				"    env: [{name: INIT, value: '{{ .Values.op.init }}'}]"),
			want: map[string][]ImageUse{image: podUse, "example.com/op/sidecar:v1": podUse,
				"example.com/op/init:v1": podUse}},
		{name: "default image a value replaces",
			manifest: podManifest("name: c\n{{ if .Values.op.image }}\n    image: '{{ .Values.op.image }}'\n" +
				"{{ else }}\n    image: example.com/op/default:v1\n{{ end }}"),
			want: map[string][]ImageUse{image: podUse}},
		{name: "default image volume a value replaces",
			manifest: podManifest("name: c\n    image: "+image) + `  volumes:
  - name: plugin
    image:
      pullPolicy: IfNotPresent
{{ if .Values.op.sidecar }}
      reference: '{{ .Values.op.sidecar }}'
{{ else }}
      reference: example.com/op/default:v1
{{ end }}
`,
			want: map[string][]ImageUse{
				image: podUse,
				"example.com/op/sidecar:v1": {{Source: SourceManifest,
					ImageUse: bom.ImageUse{Kind: "Pod", Name: "p", PullPolicy: "IfNotPresent"}}},
			}},
		{name: "default image a value replaces beside an object with a YAML alias and no image",
			manifest: podManifest("name: c\n{{ if .Values.op.image }}\n    image: '{{ .Values.op.image }}'\n"+
				"{{ else }}\n    image: example.com/op/default:v1\n{{ end }}") + "---\nkind: ConfigMap\ndata: {a: &a x, b: *a}\n",
			want: map[string][]ImageUse{image: podUse}},
		{name: "image a value replaces in one container and leaves out in another",
			manifest: podManifest("name: c\n{{ if .Values.op.image }}\n    image: '{{ .Values.op.image }}'\n" +
				"{{ else }}\n    image: " + off + "\n{{ end }}\n{{ if .Values.op.unset }}\n  - name: d\n    image: " + off + "\n{{ end }}"),
			want: map[string][]ImageUse{image: podUse, off: podUse}},
		{name: "repeated flag the values leave out",
			manifest: podManifest("name: c\n    image: " + image + "\n    args:\n    - '--sidecar={{ .Values.op.sidecar }}'\n" +
				"{{ if .Values.op.unset }}\n    - --sidecar=" + off + "\n{{ end }}"),
			want: map[string][]ImageUse{image: podUse, "example.com/op/sidecar:v1": podUse, off: podUse}},
		{name: "file with a YAML alias the values leave out",
			manifest: "{{ if .Values.op.unset }}\n" + podManifest("image: "+off) + "x: &x 1\ny: *x\n{{ end }}\n",
			want:     map[string][]ImageUse{off: podUse}},
		{name: "image in an object a value names",
			manifest: strings.Replace(podManifest("image: "+image), "name: p", "name: '{{ .Values.op.pod }}'", 1),
			want:     map[string][]ImageUse{image: podUse}},
		{name: "container the values leave out before one with no name",
			manifest: podManifest("image: '{{ .Values.op.image }}'\n{{ if .Values.op.unset }}\n  - image: " + off +
				"\n{{ end }}\n  - image: '{{ .Values.op.sidecar }}'"),
			want: map[string][]ImageUse{image: podUse, off: podUse, "example.com/op/sidecar:v1": podUse}},
		{name: "file that is YAML only once rendered",
			manifest: podManifest("image: '{{ .Values.op.image }}'") +
				"{{ if .Values.op.unset }}\n  - image: " + off + "\n: [\n{{ end }}\n",
			want: map[string][]ImageUse{image: podUse}},
		{name: "driver with a tag a value supplies, before one the values leave out",
			manifest: policy + "    version: '{{ .Values.op.doca }}'\n{{ if .Values.op.unset }}\n---\n" +
				policy + "    version: " + digest + "\n{{ end }}\n",
			want:     map[string][]ImageUse{pinned: driverUse},
			wantWarn: "driver image " + doca + " not listed"},
		{name: "driver a value turns off",
			manifest: policy + "    version: " + digest + "\n    enabled: {{ .Values.op.off }}\n",
			want:     map[string][]ImageUse{pinned: driverUse}},
		{name: "driver a value leaves on",
			manifest: policy + "    version: doca3.2.0\n    enabled: {{ not .Values.op.off }}\n",
			wantWarn: "driver image " + doca + " not listed"},
		{name: "manifest a value makes unreadable",
			manifest: podManifest("image: "+image) + "x: {{ .Values.op.broken }}\n",
			want:     map[string][]ImageUse{image: podUse},
			wantWarn: "manifest image extraction failed " + renderedPath + " (rendered): "},
		{name: "manifest that does not render", manifest: `{{ index .Values.other "a" "b" }}`,
			wantMsg: `the manifests of component "op" do not render with its values: [INVALID_REQUEST] render ` + renderedPath},
		{name: "manifest a value gives a cyclic YAML alias",
			manifest: podManifest("image: "+image) + "x: {{ .Values.op.cycle }}\n",
			wantMsg:  `cyclic YAML alias in component "op" manifest "` + renderedPath + ` (rendered)"`},
		{name: "image descriptor a value makes invalid",
			manifest: podManifest("image: "+image) + "---\nkind: Op\nspec:\n  image:\n    repository: '{{ .Values.op.repository }}'\n    tag: v1\n",
			want:     map[string][]ImageUse{image: podUse},
			wantWarn: `invalid structured image descriptor in component "op" manifest "` + renderedPath + ` (rendered)"`, wantNotice: true},
		{name: "container images with no tag, digest or registry host",
			manifest: podManifest("image: '{{ .Values.op.bare }}'\n  initContainers:\n  - image: busybox"),
			want:     map[string][]ImageUse{"nvidia/app": podUse, "busybox": podUse}},
		{name: "container image with no tag that is not a valid reference",
			manifest: podManifest("image: Nvidia/App"),
			wantWarn: "manifest " + renderedPath + ` names image "Nvidia/App"`, wantNotice: true},
		{name: "image that is not a valid reference",
			manifest: podManifest("image: '{{ .Values.op.image }}@sha256:abc'\n    args: ['--sidecar={{ .Values.op.sidecar }}']"),
			want:     map[string][]ImageUse{"example.com/op/sidecar:v1": podUse},
			wantWarn: "manifest " + renderedPath + ` names image "` + image + `@sha256:abc"`, wantNotice: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var notices []deprecation.Notice
			previous := warnDeprecated
			warnDeprecated = func(n deprecation.Notice) { notices = append(notices, n) }
			t.Cleanup(func() { warnDeprecated = previous })

			ref := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, ManifestFiles: []string{renderedPath},
				Overrides: map[string]any{"image": image, "sidecar": "example.com/op/sidecar:v1",
					"init": "example.com/op/init:v1", "bare": "nvidia/app", "doca": "doca3.2.0", "pod": "p", "off": false, "broken": "[",
					"cycle": "&l [*l]"}}
			rec := &recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{ref}}
			rec.BindDataProvider(&inMemoryDataProvider{files: map[string][]byte{renderedPath: []byte(tt.manifest)}})

			got, err := NewLister(WithHelmRenderer(&helmtest.MockRenderer{})).Discover(t.Context(), rec)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			if want := slices.Sorted(maps.Keys(tt.want)); !slices.Equal(got.Images, want) {
				t.Errorf("images = %v, want %v", got.Images, want)
			}
			ci := got.Components[0]
			if !maps.EqualFunc(ci.Uses, tt.want, slices.Equal[[]ImageUse]) {
				t.Errorf("uses = %+v, want %+v", ci.Uses, tt.want)
			}
			var wantWarnings []string
			if tt.wantWarn != "" {
				wantWarnings = []string{tt.wantWarn}
			}
			if !slices.EqualFunc(ci.Warnings, wantWarnings, strings.Contains) {
				t.Errorf("warnings = %v, want %v", ci.Warnings, wantWarnings)
			}
			var wantNotices []deprecation.Notice
			if tt.wantNotice {
				wantNotices = []deprecation.Notice{invalidImageNotice}
			}
			if !slices.Equal(notices, wantNotices) {
				t.Errorf("notices = %+v, want %+v", notices, wantNotices)
			}
		})
	}
}

// TestDiscover_ManifestOnlyValuesFailClosed checks that a component with
// manifests, no chart and no images.yaml fails when its values cannot be
// prepared.
func TestDiscover_ManifestOnlyValuesFailClosed(t *testing.T) {
	tests := []struct {
		name       string
		valuesFile string
		overrides  []config.ComponentPath
		wantCode   errors.ErrorCode
		wantMsg    string
	}{
		{name: "values file that does not exist", valuesFile: "components/op/none.yaml",
			wantCode: errors.ErrCodeInternal, wantMsg: `values file "components/op/none.yaml"`},
		{name: "override below a string", overrides: []config.ComponentPath{mustParseOverride(t, "op:image.tag=v2")},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "failed to apply --set value overrides"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{{
				Name: "op", Type: recipe.ComponentTypeHelm, ManifestFiles: []string{renderedPath},
				ValuesFile: tt.valuesFile, Overrides: map[string]any{"image": "example.com/op/server:v1"}}}}
			list, err := NewLister(WithHelmRenderer(&helmtest.MockRenderer{}), WithValueOverridesForTest(t, tt.overrides)).
				Discover(t.Context(), rec)
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if list != nil {
				t.Errorf("Discover() = %+v, want no list", list)
			}
		})
	}
}

// TestDiscover_ListsPartitionImageOfGB200GKERecipe checks that a shipped recipe
// lists the partition image its overlay sets, under a profile that turns the
// driver installer on.
func TestDiscover_ListsPartitionImageOfGB200GKERecipe(t *testing.T) {
	criteria := &recipe.Criteria{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorGB200,
		OS: recipe.CriteriaOSCOS, Intent: recipe.CriteriaIntentTraining}
	rec, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), criteria, "gpuStack=bundle-installer")
	if err != nil {
		t.Fatalf("BuildFromCriteriaWithProfile() error = %v", err)
	}
	ref := rec.GetComponentRef("gcp-driver-installer")
	if ref == nil {
		t.Fatal("recipe has no gcp-driver-installer")
	}
	want, _ := ref.Overrides["partitionGpuImage"].(string)
	if want == "" {
		t.Fatal("recipe sets no partitionGpuImage")
	}

	list, err := NewLister(WithHelmRenderer(&helmtest.MockRenderer{})).Discover(t.Context(), rec)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	i := slices.IndexFunc(list.Components, func(c ComponentImages) bool { return c.Component == ref.Name })
	if i < 0 || !slices.Contains(list.Components[i].Images, want) {
		t.Errorf("components = %+v, want %s to list %s", list.Components, ref.Name, want)
	}
}

// TestDiscover_EveryEmbeddedLeaf checks that every shipped leaf recipe passes
// discovery's manifest checks and runs no manifest image that v2.0.0 refuses,
// under its default profile and under the one that turns the GKE driver
// installer on.
func TestDiscover_EveryEmbeddedLeaf(t *testing.T) {
	var invalidImage atomic.Bool // Discover reads components concurrently
	previous := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) {
		if n == invalidImageNotice {
			invalidImage.Store(true)
		}
	}
	t.Cleanup(func() { warnDeprecated = previous })

	store, err := recipe.LoadMetadataStoreFor(t.Context(), nil)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor() error = %v", err)
	}
	entries, err := store.ListCatalogWithProfiles(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListCatalogWithProfiles() error = %v", err)
	}
	offers := map[string]bool{}
	for _, e := range entries {
		offers[e.Name] = e.Profile != nil && e.Profile.Name == "gpuStack" &&
			slices.Contains(e.Profile.Values, "bundle-installer")
	}
	lister := NewLister(WithHelmRenderer(&helmtest.MockRenderer{}))
	for _, profile := range []string{"", "gpuStack=bundle-installer"} {
		leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{
			ProfileForCriteria: func(*recipe.Criteria) string { return profile }})
		if err != nil {
			t.Fatalf("ResolveLeaves(%q) error = %v", profile, err)
		}
		checked := 0
		for _, leaf := range leaves {
			if profile != "" && !offers[leaf.Entry.Name] {
				continue
			}
			if leaf.Err != nil {
				t.Errorf("resolve %s with profile %q: %v", leaf.Entry.Name, profile, leaf.Err)
				continue
			}
			checked++
			if _, err := lister.Discover(t.Context(), leaf.Result); err != nil {
				t.Errorf("Discover(%s, %q) error = %v", leaf.Entry.Name, profile, err)
			}
			if invalidImage.Swap(false) {
				t.Errorf("Discover(%s, %q) finds a manifest image that is not valid", leaf.Entry.Name, profile)
			}
		}
		if checked == 0 {
			t.Errorf("no leaf checked with profile %q", profile)
		}
	}
}
