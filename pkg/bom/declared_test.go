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
		{"manifests entries", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}]}
`, "field manifests not found"},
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
		{"no entries", "component: c\n", "declares no charts"},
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
