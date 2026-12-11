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

package bom

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const declaredValid = `component: c
charts:
  - repository: oci://example.com/charts
    chart: c
    sourceVersion: 1.0.0
    launched:
      - image: example.com/c/initc:1.0.0
        template: '{{env "INIT_IMAGE"}}'
        source: INIT_IMAGE env of the operator
      - image: example.com/c/extra:1.0.0
        source: compiled-in default
  - repository: https://mirror.example.com
    chart: c
    sourceVersion: 1.0.0
    launched:
      - image: mirror.example.com/c/initc:1.0.0
        source: INIT_IMAGE env of the operator
`

func TestParseDeclaredImages(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string // substring, empty when valid
	}{
		{"valid", declaredValid, ""},
		{"empty", "", `declared images document of component "c" is empty`},
		{"unknown field", "component: c\nextra: 1\n", `parse declared images of component "c"`},
		{"manifests only", `component: c
manifests:
  - {operatorImage: "example.com/c/op:1", launched: [{image: "a:1", source: s}]}
`, ""},
		{"digest-only operatorImage", `component: c
manifests:
  - {operatorImage: "example.com/c/op@sha256:` + testDigest + `", launched: [{image: "a:1", source: s}]}
`, ""},
		{"unknown field on a manifest entry", `component: c
manifests:
  - {operatorImage: "op:1", sourceVersion: "1", launched: [{image: "a:1", source: s}]}
`, "field sourceVersion not found"},
		{"rendered list on a manifest entry", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}], rendered: []}
`, "field rendered not found"},
		{"manifest entry without operatorImage", `component: c
manifests:
  - {launched: [{image: "a:1", source: s}]}
`, "manifest entry needs operatorImage"},
		{"untagged operatorImage", `component: c
manifests:
  - {operatorImage: "example.com/c/op", launched: [{image: "a:1", source: s}]}
`, `manifest entry operatorImage "example.com/c/op": needs a tag or digest`},
		{"invalid operatorImage", `component: c
manifests:
  - {operatorImage: "Bad:Ref:1", launched: [{image: "a:1", source: s}]}
`, `manifest entry operatorImage "Bad:Ref:1"`},
		{"duplicate operatorImage", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}]}
  - {operatorImage: "op:1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry for operator image op:1"},
		{"manifest entry lists no images", `component: c
manifests:
  - {operatorImage: "op:1", launched: []}
`, `operator image op:1 lists no launched images, which every manifests entry needs. Restore them, ` +
			`or, if its operator no longer launches images its manifests do not render, remove the entry`},
		{"manifest entry without a launched list", `component: c
manifests:
  - {operatorImage: "op:1"}
`, `operator image op:1 lists no launched images, which every manifests entry needs. Restore them, ` +
			`or, if its operator no longer launches images its manifests do not render, remove the entry`},
		{"manifest entry with an untagged image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "example.com/a", source: s}]}
`, `operator image op:1: image "example.com/a": needs a tag or digest`},
		{"manifest entry with an invalid image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "Bad:Ref:1", source: s}]}
`, `operator image op:1: image "Bad:Ref:1"`},
		{"manifest entry image without source", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1"}]}
`, `operator image op:1: image "a:1" has no source`},
		{"manifest entry lists an image twice", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}, {image: "a:1", source: t}]}
`, `operator image op:1 lists image "a:1" twice`},
		{"template on a manifest entry image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", template: '{{env "A"}}', source: s}]}
`, ""},
		{"manifest entry template that does not parse", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", template: '{{env "A"', source: s}]}
`, `operator image op:1: image "a:1" template: template: image:1: unclosed action`},
		{"values entries", `component: c
values:
  - {path: version, value: "1.0", launched: [{image: "a:1", source: s}]}
`, "field values not found"},
		{"images list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", images: [{image: "a:1", source: s}]}
`, "field images not found"},
		{"template", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{env "A"}}', source: s}]}
`, ""},
		{"template with envOr", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: 'a:{{envOr "TAG" "1"}}', source: s}]}
`, ""},
		{"template that does not parse", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{env "A"', source: s}]}
`, `chart r c@1: image "a:1" template: template: image:1: unclosed action`},
		{"template with an unknown function", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{nope "A"}}', source: s}]}
`, `image "a:1" template: template: image:1: function "nope" not defined`},
		{"enabledBy on an image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, "field enabledBy not found"},
		{"no component", "charts: []\n", `name component ""`},
		{"other component", "component: d\ncharts: []\n", `of component "c" name component "d"`},
		{"no entries", "component: c\n", "declares no charts or manifests"},
		{"empty charts and manifests", "component: c\ncharts: []\nmanifests: []\n", "declares no charts or manifests"},
		{"chart missing version", `component: c
charts:
  - repository: r
    chart: c
    launched: [{image: "a:1", source: s}]
`, "needs repository, chart and sourceVersion"},
		{"chart missing repository", `component: c
charts:
  - {chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
`, "needs repository, chart and sourceVersion"},
		{"HTTPS chart with a bare v version", `component: c
charts:
  - {repository: "https://r", chart: c, sourceVersion: v, launched: [{image: "a:1", source: s}]}
`, "needs repository, chart and sourceVersion"},
		{"slash-only repository", `component: c
charts:
  - {repository: "/", chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
`, "needs repository, chart and sourceVersion"},
		{"chart missing chart", `component: c
charts:
  - {repository: r, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
`, "needs repository, chart and sourceVersion"},
		{"duplicate chart", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"duplicate chart under another path prefix", `component: c
charts:
  - {repository: r, chart: org/c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"duplicate chart under a trailing slash", `component: c
charts:
  - {repository: "oci://r", chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
  - {repository: "oci://r/", chart: c, sourceVersion: "1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"duplicate HTTPS chart under a v prefix", `component: c
charts:
  - {repository: "https://r", chart: c, sourceVersion: 3.0.26, launched: [{image: "a:1", source: s}]}
  - {repository: "https://r", chart: c, sourceVersion: v3.0.26, launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"duplicate chart under repeated trailing slashes", `component: c
charts:
  - {repository: "oci://r", chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}]}
  - {repository: "oci://r//", chart: c, sourceVersion: "1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"chart lists no images", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: []}
`, "lists no launched or rendered images"},
		{"chart without a launched list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1"}
`, "lists no launched or rendered images"},
		{"chart with empty launched and rendered lists", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [], rendered: []}
`, "lists no launched or rendered images"},
		{"untagged image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "example.com/a", source: s}]}
`, "needs a tag or digest"},
		{"invalid image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "Bad:Ref:1", source: s}]}
`, `image "Bad:Ref:1"`},
		{"image without source", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1"}]}
`, "has no source"},
		{"duplicate image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", source: s}, {image: "a:1", source: t}]}
`, "twice"},
		{"second YAML document", declaredValid + "---\ncomponent: d\n",
			`declared images of component "c" hold more than one YAML document`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseDeclaredImages("c", []byte(tt.data))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseDeclaredImages() error = %v", err)
				}
				if got.Component != "c" {
					t.Errorf("Component = %q, want c", got.Component)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

func TestParseDeclaredImagesLaunchingComponents(t *testing.T) {
	entry := func(component, lists string) string {
		return "component: " + component + "\ncharts:\n  - {repository: r, chart: c, sourceVersion: \"1\", " + lists + "}\n"
	}
	const (
		launched = `launched: [{image: "example.com/initc:1", source: env}]`
		rendered = `rendered: [{image: "example.com/operator:1", pins: [{tag: image.tag}]}]`
	)
	tests := []struct {
		name      string
		component string
		data      string
		wantErr   string // substring, empty when valid
	}{
		{"listed component with launched images", "grove", entry("grove", launched), ""},
		{"listed component with launched and rendered images", "grove", entry("grove", launched+", "+rendered), ""},
		{"listed component with rendered images only", "grove", entry("grove", rendered),
			`chart r c@1 lists no launched images, which every entry of a component in LaunchingComponents needs`},
		{"unlisted component with rendered images only", "op", entry("op", rendered), ""},
		{"listed component with a manifests entry that lists no launched images", "grove",
			"component: grove\nmanifests:\n  - {operatorImage: \"op:1\", launched: []}\n",
			`operator image op:1 lists no launched images, which every manifests entry needs`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDeclaredImages(tt.component, []byte(tt.data))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseDeclaredImages() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

func TestLaunchingComponents(t *testing.T) {
	got := LaunchingComponents()
	if want := []string{"agentgateway", "grove", "runai-cluster"}; !slices.Equal(got, want) {
		t.Fatalf("LaunchingComponents() = %v, want %v", got, want)
	}
	got[0] = "changed"
	if LaunchingComponents()[0] != "agentgateway" {
		t.Error("LaunchingComponents() returned the package's own slice")
	}
}

func TestParseDeclaredImagesDecodesEntries(t *testing.T) {
	got, err := ParseDeclaredImages("c", []byte(declaredValid))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	want := &DeclaredImages{Component: "c", Charts: []DeclaredChart{
		{Repository: "oci://example.com/charts", Chart: "c", SourceVersion: "1.0.0", Launched: []DeclaredImage{
			{Image: "example.com/c/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`, Source: "INIT_IMAGE env of the operator"},
			{Image: "example.com/c/extra:1.0.0", Source: "compiled-in default"},
		}},
		{Repository: "https://mirror.example.com", Chart: "c", SourceVersion: "1.0.0", Launched: []DeclaredImage{
			{Image: "mirror.example.com/c/initc:1.0.0", Source: "INIT_IMAGE env of the operator"},
		}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDeclaredImages() = %+v, want %+v", got, want)
	}

	got, err = ParseDeclaredImages("c", []byte(declaredManifests))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	want = &DeclaredImages{Component: "c", Manifests: []DeclaredManifest{
		{OperatorImage: "example.com/c/op:v1@sha256:" + testDigest, Launched: []DeclaredImage{
			{Image: "docker.io/library/alpine:3.10", Source: "compiled-in default"},
		}},
		{OperatorImage: "example.com/c/helper:v1", Launched: []DeclaredImage{
			{Image: "example.com/c/helper-init:v1", Source: "HELPER_INIT_IMAGE env"},
		}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDeclaredImages() = %+v, want %+v", got, want)
	}
}

const testDigest = "45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"

const declaredManifests = `component: c
manifests:
  - operatorImage: example.com/c/op:v1@sha256:` + testDigest + `
    launched:
      - image: docker.io/library/alpine:3.10
        source: compiled-in default
  - operatorImage: example.com/c/helper:v1
    launched:
      - image: example.com/c/helper-init:v1
        source: HELPER_INIT_IMAGE env
`

func TestDeclaredImagesManifestsFor(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(declaredManifests))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	hub, err := ParseDeclaredImages("c", []byte(`component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	chartsOnly, err := ParseDeclaredImages("c", []byte(declaredValid))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	versions, err := ParseDeclaredImages("c", []byte(`component: c
manifests:
  - {operatorImage: "example.com/c/op:v1", launched: [{image: "a:1", source: s}]}
  - {operatorImage: "example.com/c/op:v2", launched: [{image: "a:2", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	hubPair, err := ParseDeclaredImages("c", []byte(`component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}]}
  - {operatorImage: "example.com/c/other:1", launched: [{image: "b:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	op := "example.com/c/op:v1@sha256:" + testDigest

	tests := []struct {
		name    string
		d       *DeclaredImages
		images  []string
		want    []string // operatorImage of each entry returned, in file order
		wantMsg string   // substring, empty when entries are expected
	}{
		{"one match among other images", d, []string{"example.com/c/sidecar:2", op}, []string{op}, ""},
		{"two declared operators both deployed", d, []string{"example.com/c/helper:v1", op},
			[]string{op, "example.com/c/helper:v1"}, ""},
		{"no match", d, []string{"example.com/c/sidecar:2"}, nil,
			`component "c": no entry for an operator image among the images its manifests deploy, ["example.com/c/sidecar:2"]. ` +
				"Add a manifests entry whose operatorImage is the operator image its manifests deploy"},
		{"no images", d, nil, nil, "no entry for an operator image among the images its manifests deploy, []"},
		{"another tag of a declared operator", d, []string{"example.com/c/op:v2"}, nil,
			"no entry for operator image example.com/c/op:v2, which its manifests deploy. Add a manifests entry"},
		{"another digest of a declared operator", d, []string{"example.com/c/op:v1@sha256:" + strings.Repeat("0", 64)},
			nil, "no entry for operator image example.com/c/op:v1@sha256:0000"},
		{"another version beside a declared one", d, []string{"example.com/c/helper:v2", op}, nil,
			"no entry for operator image example.com/c/helper:v2"},
		{"another spelling of a declared Docker Hub operator", hub, []string{"docker.io/library/op:1"}, nil,
			"no entry for operator image docker.io/library/op:1"},
		{"another tag of a declared Docker Hub operator", hub, []string{"library/op:2"}, nil,
			"no entry for operator image library/op:2"},
		{"a declared Docker Hub operator spelled with index.docker.io", hub, []string{"index.docker.io/library/op:1"}, nil,
			"no entry for operator image index.docker.io/library/op:1"},
		{"repeated images named once, sorted", d, []string{"example.com/c/z:1", "example.com/c/a:1", "example.com/c/z:1"},
			nil, `deploy, ["example.com/c/a:1" "example.com/c/z:1"]`},
		{"image that does not parse beside a declared operator", d, []string{"Bad:Ref:1", op}, []string{op}, ""},
		{"deployed operator image repeated", d, []string{op, op}, []string{op}, ""},
		{"untagged reference to a declared operator beside a match", d, []string{"example.com/c/helper", op}, nil,
			"no entry for operator image example.com/c/helper, which its manifests deploy"},
		{"another letter case of a declared operator's registry beside a match", d,
			[]string{"Example.COM/c/helper:v1", op}, nil, "no entry for operator image Example.COM/c/helper:v1"},
		{"malformed digest of a declared operator beside a match", d,
			[]string{"example.com/c/helper:v1@sha256:bad", op}, nil, "no entry for operator image example.com/c/helper:v1@sha256:bad"},
		{"one of two declared versions deployed", versions, []string{"example.com/c/op:v1"},
			[]string{"example.com/c/op:v1"}, ""},
		{"malformed digest of a declared Docker Hub operator under index.docker.io beside a match", hubPair,
			[]string{"index.docker.io/library/op:1@sha256:bad", "example.com/c/other:1"}, nil,
			"no entry for operator image index.docker.io/library/op:1@sha256:bad"},
		{"malformed digest of a declared Docker Hub operator under a bare index.docker.io name beside a match", hubPair,
			[]string{"index.docker.io/op:1@sha256:bad", "example.com/c/other:1"}, nil,
			"no entry for operator image index.docker.io/op:1@sha256:bad"},
		{"colon in place of @ before a declared Docker Hub operator's digest beside a match", hubPair,
			[]string{"index.docker.io/op:sha256:" + testDigest, "example.com/c/other:1"}, nil,
			"no entry for operator image index.docker.io/op:sha256:"},
		{"two extra colons on a declared operator's reference beside a match", d,
			[]string{"example.com/c/helper:v1:x:y", op}, nil, "no entry for operator image example.com/c/helper:v1:x:y"},
		{"colon in place of @ before a declared operator's digest beside a match", d,
			[]string{"example.com/c/helper:sha256:" + testDigest, op}, nil,
			"no entry for operator image example.com/c/helper:sha256:"},
		{"file with only chart entries", chartsOnly, []string{op}, nil, "no entry for an operator image"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.d.ManifestsFor(tt.images)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ManifestsFor() error = %v", err)
			}
			var ops []string
			for _, m := range got {
				ops = append(ops, m.OperatorImage)
			}
			if !reflect.DeepEqual(ops, tt.want) {
				t.Errorf("ManifestsFor() = %v, want %v", ops, tt.want)
			}
		})
	}
}

func TestDeclaredImagesLaunchedFor(t *testing.T) {
	parse := func(data string) *DeclaredImages {
		t.Helper()
		d, err := ParseDeclaredImages("c", []byte(data))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	charts := parse(declaredValid)
	manifests := parse(declaredManifests)
	mixed := parse(declaredValid + strings.TrimPrefix(declaredManifests, "component: c\n"))
	op := "example.com/c/op:v1@sha256:" + testDigest

	tests := []struct {
		name    string
		d       *DeclaredImages
		c       DeployedComponent
		want    []string
		wantMsg string // substring, empty when images are expected
	}{
		{"helm chart entry", charts, DeployedComponent{Type: TypeHelm, Repository: "https://mirror.example.com",
			Chart: "c", Version: "1.0.0", ManifestImages: []string{op}}, []string{"mirror.example.com/c/initc:1.0.0"}, ""},
		{"helm chart with no entry", charts, DeployedComponent{Type: TypeHelm, Repository: "oci://example.com/charts",
			Chart: "c", Version: "9.0.0"}, nil, "no entry for chart oci://example.com/charts c@9.0.0"},
		{"helm chart in a file that also has manifests entries", mixed, DeployedComponent{Type: TypeHelm,
			Repository: "https://mirror.example.com", Chart: "c", Version: "1.0.0"}, nil,
			`component "c": a component that deploys a Helm chart takes charts entries only, not manifests entries`},
		{"manifest entries of every deployed operator, in file order", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/c/helper:v1", op}},
			[]string{"docker.io/library/alpine:3.10", "example.com/c/helper-init:v1"}, ""},
		{"manifest with no entry", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/x:1"}}, nil,
			"no entry for an operator image among the images its manifests deploy"},
		{"manifest in a file that also has charts entries", mixed, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{op}}, nil,
			`component "c": a component that deploys no Helm chart or Kustomize source takes manifests entries only, ` +
				`not charts entries`},
		{"manifest deploying another version of a declared operator", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/c/helper:v2", op}}, nil,
			"no entry for operator image example.com/c/helper:v2, which its manifests deploy"},
		{"kustomize", charts, DeployedComponent{Type: TypeKustomize}, nil,
			`component "c" declares images in images.yaml, which does not support a Kustomize source`},
		{"unknown type", charts, DeployedComponent{Type: "Helm"}, nil,
			`component "c" has unknown deployment type "Helm", want "helm", "kustomize" or "manifest"`},
		{"empty type", charts, DeployedComponent{}, nil, `component "c" has unknown deployment type ""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.d.LaunchedFor(tt.c)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("LaunchedFor() error = %v", err)
			}
			var images []string
			for _, i := range got {
				images = append(images, i.Image)
			}
			if !reflect.DeepEqual(images, tt.want) {
				t.Errorf("LaunchedFor() = %v, want %v", images, tt.want)
			}
		})
	}
}

func TestDeclaredImagesChartFor(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(declaredValid+`  - repository: https://third.example.com
    chart: other
    sourceVersion: 3.0.0
    launched:
      - image: example.com/other:3.0.0
        source: env
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	single, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - {repository: oci://example.com/charts, chart: c, sourceVersion: 1.0.0, launched: [{image: "a:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	split, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - {repository: https://ngc.example.com, chart: c, sourceVersion: 2.0.0, launched: [{image: "ngc:2", source: s}]}
  - {repository: oci://vendor.example.com, chart: c, sourceVersion: 1.0.0, launched: [{image: "vendor:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	slashed, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - {repository: "oci://slash.example.com/", chart: c, sourceVersion: 1.0.0, launched: [{image: "slash:1", source: s}]}
  - {repository: oci://other.example.com, chart: c, sourceVersion: 1.0.0, launched: [{image: "other:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	versioned, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - {repository: https://h.example.com, chart: plain, sourceVersion: 3.0.26, launched: [{image: "plain:1", source: s}]}
  - {repository: https://h.example.com, chart: prefixed, sourceVersion: v3.0.26, launched: [{image: "prefixed:1", source: s}]}
  - {repository: oci://o.example.com, chart: tagged, sourceVersion: v1.7.0, launched: [{image: "tagged:1", source: s}]}
  - {repository: oci://o.example.com, chart: underscore, sourceVersion: 1.2.3_b, launched: [{image: "underscore:1", source: s}]}
  - {repository: oci://o.example.com, chart: plus, sourceVersion: 1.2.3+b, launched: [{image: "plus:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	twoTags, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - {repository: oci://o.example.com, chart: c, sourceVersion: 1.7.0, launched: [{image: "plain:1", source: s}]}
  - {repository: oci://o.example.com, chart: c, sourceVersion: v1.7.0, launched: [{image: "prefixed:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	manifestsOnly, err := ParseDeclaredImages("c", []byte(declaredManifests))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}

	tests := []struct {
		name                       string
		d                          *DeclaredImages
		repository, chart, version string
		wantRepository             string
		wantMsg                    string // substring, empty when an entry is expected
	}{
		{"same repository wins", d, "https://mirror.example.com", "c", "1.0.0", "https://mirror.example.com", ""},
		{"chart path prefix ignored", d, "oci://example.com/charts", "example/c", "1.0.0", "oci://example.com/charts", ""},
		{"relocated repository, single match", single, "oci://registry.internal/charts", "c", "1.0.0",
			"oci://example.com/charts", ""},
		{"relocated repository, ambiguous", d, "oci://registry.internal/charts", "c", "1.0.0", "",
			"matches 2 entries from other repositories"},
		{"two tags of one OCI repository relocated to HTTPS are ambiguous", twoTags, "https://mirror.internal", "c",
			"1.7.0", "", "matches 2 entries from other repositories"},
		{"version with no entry", d, "oci://example.com/charts", "c", "2.0.0", "",
			`component "c": no entry for chart oci://example.com/charts c@2.0.0`},
		{"chart with no entry", d, "https://third.example.com", "missing", "3.0.0", "", "no entry for chart"},
		{"file with only manifest entries", manifestsOnly, "oci://example.com/charts", "c", "1.0.0", "",
			`component "c": no entry for chart oci://example.com/charts c@1.0.0`},
		{"entry trailing slash names the same repository", slashed, "oci://slash.example.com", "c", "1.0.0",
			"oci://slash.example.com/", ""},
		{"repeated trailing slashes name the same repository", slashed, "oci://slash.example.com//", "c", "1.0.0",
			"oci://slash.example.com/", ""},
		{"known repository at another version ignores other publishers", split, "https://ngc.example.com", "c",
			"1.0.0", "", "no entry for chart https://ngc.example.com c@1.0.0"},
		{"trailing slash names the same repository", split, "https://ngc.example.com/", "c", "1.0.0", "",
			"no entry for chart https://ngc.example.com/ c@1.0.0"},
		{"unknown repository falls back to the only match", split, "oci://registry.internal", "c", "1.0.0",
			"oci://vendor.example.com", ""},
		{"HTTPS entry matched by a v-prefixed version", versioned, "https://h.example.com", "plain", "v3.0.26",
			"https://h.example.com", ""},
		{"HTTPS v-prefixed entry matched without the v", versioned, "https://h.example.com", "prefixed", "3.0.26",
			"https://h.example.com", ""},
		{"OCI v-prefixed entry not matched without the v", versioned, "oci://o.example.com", "tagged", "1.7.0", "",
			"no entry for chart oci://o.example.com tagged@1.7.0"},
		{"OCI entry with underscore matched by plus", versioned, "oci://o.example.com", "underscore", "1.2.3+b",
			"oci://o.example.com", ""},
		{"OCI entry with plus matched by underscore", versioned, "oci://o.example.com", "plus", "1.2.3_b",
			"oci://o.example.com", ""},
		{"OCI entry relocated to HTTPS compares without the v", versioned, "https://mirror.internal", "tagged", "1.7.0",
			"oci://o.example.com", ""},
		{"OCI entry with underscore relocated to HTTPS matched by plus", versioned, "https://mirror.internal",
			"underscore", "1.2.3+b", "oci://o.example.com", ""},
		{"HTTPS v-prefixed entry relocated to OCI matched without the v", versioned, "oci://mirror.internal",
			"prefixed", "3.0.26", "https://h.example.com", ""},
		{"HTTPS entry relocated to OCI matched by a v-prefixed tag", versioned, "oci://mirror.internal",
			"plain", "v3.0.26", "https://h.example.com", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.d.ChartFor(tt.repository, tt.chart, tt.version)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ChartFor() error = %v", err)
			}
			if got.Repository != tt.wantRepository {
				t.Errorf("ChartFor() repository = %q, want %q", got.Repository, tt.wantRepository)
			}
		})
	}
}
