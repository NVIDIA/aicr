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
manifests:
  - operatorImage: example.com/c/operator:v1@sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45
    launched:
      - image: alpine:3.10
        source: compiled-in default
charts:
  - repository: oci://example.com/charts
    chart: c
    sourceVersion: 1.0.0
    launched:
      - image: example.com/c/initc:1.0.0
        source: INIT_IMAGE env of the operator
    rendered:
      - image: example.com/c/extra:1.0.0
        enabledBy: extra.enabled
        source: rendered only when extra.enabled is true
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
		{"empty", "", "is empty"},
		{"unknown field", "component: c\nextra: 1\n", "parse declared images"},
		{"duplicate key", "component: c\ncomponent: c\n", "parse declared images"},
		{"malformed yaml", "component: [c\n", "parse declared images"},
		{"field of the wrong type", "component: c\ncharts: 5\n", "parse declared images"},
		{"no component", "charts: []\n", `name component ""`},
		{"other component", "component: d\ncharts: []\n", `of component "c" name component "d"`},
		{"no entries", "component: c\n", "declares no charts, manifests or values"},
		{"values only", `component: c
values:
  - {path: version, value: "1.0", launched: [{image: "a:1", source: s}]}
`, ""},
		{"values entry missing value", `component: c
values:
  - {path: version, launched: [{image: "a:1", source: s}]}
`, "values entry needs path and value"},
		{"duplicate values entry", `component: c
values:
  - {path: version, value: "1.0", launched: [{image: "a:1", source: s}]}
  - {path: version, value: "1.0", launched: [{image: "b:1", source: s}]}
`, "duplicate entry for value version=1.0"},
		{"enabledBy on a values entry", `component: c
values:
  - {path: version, value: "1.0", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, "only a rendered image may"},
		{"chart missing version", `component: c
charts:
  - repository: r
    chart: c
    launched: [{image: "a:1", source: s}]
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
		{"chart without an image list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1"}
`, "lists no images"},
		{"images list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", images: [{image: "a:1", source: s}]}
`, "field images not found"},
		{"rendered only", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", rendered: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, ""},
		{"rendered image without enabledBy", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", rendered: [{image: "a:1", source: s}]}
`, "needs enabledBy"},
		{"enabledBy on a launched image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, "only a rendered image may"},
		{"image both launched and rendered", `component: c
charts:
  - repository: r
    chart: c
    sourceVersion: "1"
    launched: [{image: "a:1", source: s}]
    rendered: [{image: "a:1", enabledBy: x.enabled, source: s}]
`, "twice"},
		{"rendered list on a manifest entry", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}], rendered: []}
`, "field rendered not found"},
		{"chart lists no images", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: []}
`, "lists no images"},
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
		{"untagged operator image", `component: c
manifests:
  - {operatorImage: "example.com/op", launched: [{image: "a:1", source: s}]}
`, "operatorImage"},
		{"duplicate manifest", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}]}
  - {operatorImage: "op:1", launched: [{image: "b:1", source: s}]}
`, "duplicate entry"},
		{"enabledBy on a manifest entry", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, "only a rendered image may"},
		{"second YAML document", declaredValid + "---\ncomponent: d\n", "more than one YAML document"},
		{"template", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{env "A"}}', source: s}]}
`, ""},
		{"template that does not parse", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{env "A"', source: s}]}
`, "template"},
		{"template with an unknown function", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{nope "A"}}', source: s}]}
`, "template"},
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

func TestDeclaredImagesLookup(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(declaredValid))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	tests := []struct {
		name string
		got  int
		want int
	}{
		{"exact chart", entryLen(d.Chart("oci://example.com/charts", "c", "1.0.0")), 2},
		{"chart at other version", entryLen(d.Chart("oci://example.com/charts", "c", "2.0.0")), -1},
		{"chart from other repository", entryLen(d.Chart("oci://other.example.com", "c", "1.0.0")), -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %d, want %d", tt.got, tt.want)
			}
		})
	}
}

func TestParseDeclaredImagesDecodesEntries(t *testing.T) {
	got, err := ParseDeclaredImages("c", []byte(declaredValid))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	want := &DeclaredImages{
		Component: "c",
		Charts: []DeclaredChart{
			{
				Repository: "oci://example.com/charts", Chart: "c", SourceVersion: "1.0.0",
				Launched: []DeclaredImage{{Image: "example.com/c/initc:1.0.0", Source: "INIT_IMAGE env of the operator"}},
				Rendered: []DeclaredImage{{
					Image: "example.com/c/extra:1.0.0", EnabledBy: "extra.enabled",
					Source: "rendered only when extra.enabled is true",
				}},
			},
			{
				Repository: "https://mirror.example.com", Chart: "c", SourceVersion: "1.0.0",
				Launched: []DeclaredImage{{Image: "mirror.example.com/c/initc:1.0.0", Source: "INIT_IMAGE env of the operator"}},
			},
		},
		Manifests: []DeclaredManifest{{
			OperatorImage: "example.com/c/operator:v1@sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45",
			Launched:      []DeclaredImage{{Image: "alpine:3.10", Source: "compiled-in default"}},
		}},
	}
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

func TestDeclaredImagesValuesFor(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(`component: c
values:
  - {path: version, value: "1.23.0", launched: [{image: "a:1", source: s}]}
  - {path: version, value: "1.22.0", launched: [{image: "b:1", source: s}]}
  - {path: variant, value: "ubi", launched: [{image: "c:1", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}

	tests := []struct {
		name    string
		values  map[string]any
		want    []string // first image of each returned entry
		wantMsg string   // substring, empty when entries are expected
	}{
		{"each path selects its entry", map[string]any{"version": "1.22.0", "variant": "ubi"}, []string{"b:1", "c:1"}, ""},
		{"value with no entry", map[string]any{"version": "1.21.0", "variant": "ubi"}, nil,
			"no entry for value version=1.21.0"},
		{"path unset", map[string]any{"variant": "ubi"}, nil, "leave unset"},
		{"path holds null", map[string]any{"version": nil, "variant": "ubi"}, nil, "leave unset"},
		{"path holds a map", map[string]any{"version": map[string]any{"x": 1}, "variant": "ubi"}, nil,
			"not a string"},
		{"path holds an unquoted number", map[string]any{"version": 1.1, "variant": "ubi"}, nil,
			"set to float64 1.1, not a string. A number or bool needs quotes"},
		{"path holds a bool", map[string]any{"version": "1.22.0", "variant": true}, nil,
			"set to bool true, not a string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := d.ValuesFor(func(p string) (any, bool) {
				v, ok := tt.values[p]
				return v, ok
			})
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ValuesFor() error = %v", err)
			}
			first := make([]string, 0, len(got))
			for _, v := range got {
				first = append(first, v.Launched[0].Image)
			}
			if !slices.Equal(first, tt.want) {
				t.Errorf("ValuesFor() = %q, want %q", first, tt.want)
			}
		})
	}
	t.Run("nil lookup", func(t *testing.T) {
		_, err := d.ValuesFor(nil)
		errorstest.WantError(t, err, errors.ErrCodeInternal, "no values lookup")
	})
	t.Run("map value gets no quoting hint", func(t *testing.T) {
		_, err := d.ValuesFor(func(string) (any, bool) { return map[string]any{"x": 1}, true })
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "not a string")
		if strings.Contains(err.Error(), "needs quotes") {
			t.Errorf("error = %q, want no quoting hint for a map", err)
		}
	})
}

func TestDeclaredImagesImagesFor(t *testing.T) {
	parse := func(data string) *DeclaredImages {
		d, err := ParseDeclaredImages("c", []byte("component: c\n"+data))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	values := `values:
  - {path: variant, value: "ubi", launched: [{image: "v:1", source: s}]}
`
	pinned := parse(`charts:
  - repository: "https://charts.example.com"
    chart: c
    sourceVersion: 1.0.0
    launched: [{image: "c:1", source: s}]
    rendered: [{image: "r:1", enabledBy: extra.enabled, source: s}]
manifests:
  - {operatorImage: "example.com/c/operator:v1", launched: [{image: "m:1", source: s}]}
` + values)
	valuesOnly := parse(values)
	ubi := func(p string) (any, bool) { return "ubi", p == "variant" }
	chart := Deployment{Repository: "https://charts.example.com", Chart: "c", Version: "1.0.0", Lookup: ubi}

	tests := []struct {
		name    string
		d       *DeclaredImages
		dep     Deployment
		want    []string
		wantMsg string
	}{
		{name: "chart and values", d: pinned, dep: chart, want: []string{"c:1", "r:1", "v:1"}},
		{name: "manifests and values", d: pinned,
			dep: Deployment{Images: []string{"example.com/c/operator:v1"}, Lookup: ubi}, want: []string{"m:1", "v:1"}},
		{name: "values only", d: valuesOnly, dep: chart, want: []string{"v:1"}},
		{name: "undeclared chart version", d: pinned,
			dep: Deployment{Repository: chart.Repository, Chart: "c", Version: "2.0.0", Lookup: ubi}, wantMsg: "no entry for"},
		{name: "undeclared operator image", d: pinned,
			dep: Deployment{Images: []string{"example.com/c/operator:v2"}, Lookup: ubi}, wantMsg: "no entry for"},
		{name: "unset values path", d: valuesOnly,
			dep: Deployment{Lookup: func(string) (any, bool) { return nil, false }}, wantMsg: "leave unset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.d.ImagesFor(tt.dep)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ImagesFor() error = %v", err)
			}
			images := make([]string, 0, len(got))
			for _, i := range got {
				images = append(images, i.Image)
			}
			if !slices.Equal(images, tt.want) {
				t.Errorf("ImagesFor() = %q, want %q", images, tt.want)
			}
		})
	}
}

// entryLen returns the image count of c, or -1 for a nil entry.
func entryLen(c *DeclaredChart) int {
	if c == nil {
		return -1
	}
	return len(c.Launched) + len(c.Rendered)
}

func TestDeclaredImagesManifestsFor(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(`component: c
manifests:
  - {operatorImage: "example.com/c/operator:v1", launched: [{image: "a:1", source: s}]}
  - {operatorImage: "example.com/c/operator:v2", launched: [{image: "b:2", source: s}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}

	tests := []struct {
		name    string
		images  []string
		want    []string // operator images of the returned entries, nil for an error
		wantMsg string
	}{
		{name: "one operator image", images: []string{"x:1", "example.com/c/operator:v1"},
			want: []string{"example.com/c/operator:v1"}},
		{name: "both operator images", images: []string{"example.com/c/operator:v2", "example.com/c/operator:v1"},
			want: []string{"example.com/c/operator:v1", "example.com/c/operator:v2"}},
		{name: "no declared operator image", images: []string{"example.com/c/operator:v3"},
			wantMsg: "no entry for an operator image"},
		{name: "a declared version beside an undeclared one",
			images:  []string{"example.com/c/operator:v1", "example.com/c/operator:v3"},
			wantMsg: "no entry for operator image example.com/c/operator:v3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := d.ManifestsFor(tt.images)
			if tt.want == nil {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ManifestsFor() error = %v", err)
			}
			ops := make([]string, 0, len(got))
			for _, m := range got {
				ops = append(ops, m.OperatorImage)
			}
			if !slices.Equal(ops, tt.want) {
				t.Errorf("ManifestsFor() operator images = %q, want %q", ops, tt.want)
			}
		})
	}
}
