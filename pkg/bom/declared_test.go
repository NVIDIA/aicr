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
	"maps"
	"reflect"
	"slices"
	"strconv"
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

const declaredValues = `component: c
values:
  - path: serving.version
    value: "1.0"
    operatorComponent: op
    sourceVersion: v2.0
    operators:
      - container: manager
        image: example.com/op/operator:v2
        launched:
          - image: example.com/c/activator:1.0
            source: manifest in the operator image
  - path: serving.version
    value: "1.0"
    operatorComponent: op
    sourceVersion: v2.1
    operators:
      - container: manager
        image: example.com/op/operator:v2
        launched:
          - image: example.com/c/activator:1.0-1
            source: manifest in the operator image
  - path: serving.version
    value: "2"
    operatorComponent: op
    sourceVersion: v2.1
    operators:
      - container: manager
        image: example.com/op/operator:v2
        launched:
          - image: example.com/c/activator:2
            source: manifest in the operator image
`

// valuesDoc returns an images.yaml whose one values entry has the fields in
// key and one operator with launched as its launched list, each in YAML flow
// form.
func valuesDoc(key, launched string) string {
	return "component: c\nvalues:\n  - {" + key + ", operators: [{container: m, image: \"op:1\", launched: " + launched + "}]}\n"
}

func TestParseDeclaredImages(t *testing.T) {
	const (
		valuesKey    = `path: p, value: "1", operatorComponent: o, sourceVersion: "1"`
		launchedA    = `[{image: "a:1", source: s}]`
		valuesFields = "values entry needs path, value, operatorComponent and sourceVersion"
	)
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
		{"values entries", declaredValues, ""},
		{"values entry without path", valuesDoc(`value: "1", operatorComponent: o, sourceVersion: "1"`, launchedA), valuesFields},
		{"values entry without value", valuesDoc(`path: p, operatorComponent: o, sourceVersion: "1"`, launchedA), valuesFields},
		{"values entry without operatorComponent", valuesDoc(`path: p, value: "1", sourceVersion: "1"`, launchedA), valuesFields},
		{"values entry with a bare v sourceVersion",
			valuesDoc(`path: p, value: "1", operatorComponent: o, sourceVersion: v`, launchedA), valuesFields},
		{"values entry with a malformed path",
			valuesDoc(`path: "p[0]", value: "1", operatorComponent: o, sourceVersion: "1"`, launchedA),
			`values entry path "p[0]" is not a well-formed dotted path`},
		{"values entries with two paths", declaredValues +
			`  - {path: q, value: "1", operatorComponent: op, sourceVersion: "2", operators: [{container: m, image: "op:1", launched: []}]}
`, `values entries name both "serving.version" with op and "q" with op`},
		{"values entries with two operator components", declaredValues +
			`  - {path: serving.version, value: "1", operatorComponent: q, sourceVersion: "2", operators: [{container: m, image: "op:1", launched: []}]}
`, `values entries name both "serving.version" with op and "serving.version" with q`},
		{"values entry whose operator component is the component itself",
			valuesDoc(`path: p, value: "1", operatorComponent: c, sourceVersion: "1"`, launchedA),
			"values entry names the component itself as operatorComponent"},
		{"duplicate values entry under a v prefix", declaredValues +
			`  - {path: serving.version, value: "1.0", operatorComponent: op, sourceVersion: "2.0", operators: [{container: m, image: "op:1", launched: []}]}
`, `duplicate entry for serving.version "1.0" with op@2.0`},
		{"values entry whose operator launches nothing", valuesDoc(valuesKey, `[]`), ""},
		{"values entry without operators", "component: c\nvalues:\n  - {" + valuesKey + "}\n",
			`p "1" with o@1 lists no operators, which every values entry needs`},
		{"flat launched list on a values entry", "component: c\nvalues:\n  - {" + valuesKey + ", launched: " + launchedA + "}\n",
			"field launched not found"},
		{"values entry image without source", valuesDoc(valuesKey, `[{image: "a:1"}]`),
			`p "1" with o@1: operator "m" (op:1): image "a:1" has no source`},
		{"template on a values entry image", valuesDoc(valuesKey, `[{image: "a:1", template: '{{env "A"}}', source: s}]`),
			`p "1" with o@1: operator "m" (op:1) launched image "a:1" has enabledBy or template, which a values entry does not take`},
		{"enabledBy on a values entry image", valuesDoc(valuesKey, `[{image: "a:1", enabledBy: x.enabled, source: s}]`),
			`launched image "a:1" has enabledBy or template, which a values entry does not take`},
		{"pins on a values entry image", valuesDoc(valuesKey, `[{image: "a:1", pins: [{tag: a.tag}], source: s}]`),
			`launched image "a:1" has pins, which a values entry does not take. Set the reference by digest`},
		{"blockedBy on a values entry image",
			valuesDoc(valuesKey, `[{image: "a:1", blockedBy: "https://example.com/1", source: s}]`), ""},
		{"invalid blockedBy on a values entry image", valuesDoc(valuesKey, `[{image: "a:1", blockedBy: x, source: s}]`),
			`p "1" with o@1: operator "m" (op:1) launched image "a:1" blockedBy is not an https URL`},
		{"rendered list on a values entry", valuesDoc(valuesKey+`, rendered: []`, launchedA), "field rendered not found"},
		{"charts and values entries", declaredValid + strings.TrimPrefix(declaredValues, "component: c\n"),
			"declares values entries beside charts or manifests entries"},
		{"manifests and values entries", declaredManifests + strings.TrimPrefix(declaredValues, "component: c\n"),
			"declares values entries beside charts or manifests entries"},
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
		{"enabledBy on a launched image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
`, ""},
		{"enabledBy on a launched image with a template", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: '{{env "A"}}', enabledBy: x.enabled, source: s}]}
`, ""},
		{"two launched images behind one value", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.enabled, source: s}, {image: "b:1", enabledBy: x.enabled, source: s}]}
`, ""},
		{"enabledBy on a launched image beside an ungated one", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", source: s}, {image: "b:1", enabledBy: x.enabled, source: s}]}
`, ""},
		{"launched image twice behind two values", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.enabled, source: s}, {image: "a:1", enabledBy: y.enabled, source: s}]}
`, ""},
		{"launched image twice behind one value", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.enabled, source: s}, {image: "a:1", enabledBy: x.enabled, source: s}]}
`, `chart r c@1 lists image "a:1" with enabledBy "x.enabled" twice`},
		{"image in both lists of an entry behind two values", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}],
     rendered: [{image: "a:1", enabledBy: y.enabled, pins: [{tag: a.tag}]}]}
`, ""},
		{"enabledBy under another of the same list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.enabled.metrics, source: s}, {image: "b:1", enabledBy: x.enabled, source: s}]}
`, `chart r c@1: launched image "b:1": enabledBy "x.enabled" overlaps enabledBy "x.enabled.metrics", which launched ` +
			`image "a:1" has. The values that turn an entry's items on set each enabledBy to true, and a value set to ` +
			`true cannot hold another`},
		{"enabledBy under another of the other list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}],
     rendered: [{image: "b:1", enabledBy: x.enabled.metrics, pins: [{tag: b.tag}]}]}
`, `rendered image "b:1": enabledBy "x.enabled.metrics" overlaps enabledBy "x.enabled", which launched image "a:1" has`},
		{"enabledBy under another of the rendered list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", rendered: [
      {image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}]},
      {image: "b:1", enabledBy: x.enabled.metrics, pins: [{tag: b.tag}]}]}
`, `rendered image "b:1": enabledBy "x.enabled.metrics" overlaps enabledBy "x.enabled", which rendered image "a:1" has`},
		{"one enabledBy in both lists", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}],
     rendered: [{image: "b:1", enabledBy: x.enabled, pins: [{tag: b.tag}]}]}
`, ""},
		{"sibling enabledBy values", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.a, source: s}, {image: "b:1", enabledBy: x.b, source: s}]}
`, ""},
		{"enabledBy values sharing a prefix but no segment", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [
      {image: "a:1", enabledBy: x.image, source: s}, {image: "b:1", enabledBy: x.imageEnabled, source: s}]}
`, ""},
		{"enabledBy under another of an earlier chart version", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.enabled, source: s}]}
  - {repository: r, chart: c, sourceVersion: "2", launched: [{image: "a:1", enabledBy: x.enabled.metrics, source: s}]}
`, ""},
		{"enabledBy with no value on a launched image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: null, source: s}]}
`, ""},
		{"enabledBy with no value on a manifest entry image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", enabledBy: null, source: s}]}
`, ""},
		{"empty enabledBy on a launched image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: "", source: s}]}
`, `chart r c@1: launched image "a:1" has an empty enabledBy. Name the chart value that turns it on, or remove the key`},
		{"malformed enabledBy on a launched image", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: "x..enabled", source: s}]}
`, `chart r c@1: launched image "a:1": enabledBy "x..enabled" is not a well-formed dotted path. A path names map keys ` +
			`separated by dots, with no empty segment and no whitespace, bracket or backslash`},
		{"enabledBy on a launched image that indexes a list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: "x[0].enabled", source: s}]}
`, `enabledBy "x[0].enabled" is not a well-formed dotted path`},
		{"enabledBy on a launched image equal to a pin path", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.image.tag, source: s}],
     rendered: [{image: "b:1", pins: [{tag: x.image.tag}]}]}
`, `chart r c@1: launched image "a:1": enabledBy "x.image.tag" overlaps path "x.image.tag", which rendered image "b:1" ` +
			`pins, so the pin would overwrite the value that turns the image on`},
		{"enabledBy on a launched image above a pin path", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.image, source: s}],
     rendered: [{image: "b:1", pins: [{tag: x.image.tag}]}]}
`, `image "a:1": enabledBy "x.image" overlaps path "x.image.tag", which rendered image "b:1" pins`},
		{"enabledBy on a launched image below a pin path", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.image.enabled, source: s}],
     rendered: [{image: "b:1", pins: [{reference: x.image}]}]}
`, `image "a:1": enabledBy "x.image.enabled" overlaps path "x.image", which rendered image "b:1" pins`},
		{"enabledBy on a launched image sharing a prefix with a pin path", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.imageEnabled, source: s}],
     rendered: [{image: "b:1", pins: [{reference: x.image}]}]}
`, ""},
		{"enabledBy on a launched image equal to a pin path of an earlier chart version", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", rendered: [{image: "b:1", pins: [{tag: x.image.tag}]}]}
  - {repository: r, chart: c, sourceVersion: "2", launched: [{image: "a:1", enabledBy: x.image.tag, source: s}]}
`, ""},
		{"enabledBy on a launched image equal to a pin path of a later chart version", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", enabledBy: x.image.tag, source: s}]}
  - {repository: r, chart: c, sourceVersion: "2", rendered: [{image: "b:1", pins: [{tag: x.image.tag}]}]}
`, ""},
		{"enabledBy on a chart entry", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", enabledBy: x.enabled, launched: [{image: "a:1", source: s}]}
`, "field enabledBy not found"},
		{"enabledBy on a manifest entry image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", source: s}, {image: "b:1", enabledBy: x.enabled, source: s}]}
`, `operator image op:1: launched image "b:1" has enabledBy, which a manifests entry does not take. No chart value ` +
			`turns on an image the operator of vendored manifests launches`},
		{"empty enabledBy on a manifest entry image", `component: c
manifests:
  - {operatorImage: "op:1", launched: [{image: "a:1", enabledBy: "", source: s}]}
`, `operator image op:1: launched image "a:1" has enabledBy, which a manifests entry does not take`},
		{"enabledBy on a manifest entry", `component: c
manifests:
  - {operatorImage: "op:1", enabledBy: x.enabled, launched: [{image: "a:1", source: s}]}
`, "field enabledBy not found"},
		{"no component", "charts: []\n", `name component ""`},
		{"other component", "component: d\ncharts: []\n", `of component "c" name component "d"`},
		{"no entries", "component: c\n", "declares no charts, manifests or values"},
		{"charts and manifests entries", declaredValid + strings.TrimPrefix(declaredManifests, "component: c\n"),
			`declared images of component "c": declares both charts and manifests entries. A component that ` +
				`deploys an external Helm chart takes charts entries only`},
		{"empty lists", "component: c\ncharts: []\nmanifests: []\nvalues: []\n", "declares no charts, manifests or values"},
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
`, `image "Bad:Ref:1": invalid reference format`},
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
		{"malformed second YAML document", declaredValid + "---\ncomponent: [\n",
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
		{"listed component with launched images", "grove", chartsDoc("grove", launched), ""},
		{"listed component with launched and rendered images", "grove", chartsDoc("grove", launched+", "+rendered), ""},
		{"listed component with only gated launched images", "grove",
			chartsDoc("grove", `launched: [{image: "example.com/initc:1", enabledBy: initc.enabled, source: env}]`), ""},
		{"listed component with rendered images only", "grove", chartsDoc("grove", rendered),
			`chart r c@1 lists no launched images, which every entry of a component in LaunchingComponents needs`},
		{"listed component with launched images under an operator", "grove",
			chartsDoc("grove", `operators: [{container: m, image: "op:1", launched: [{image: "a:1", source: env}]}]`), ""},
		{"unlisted component with rendered images only", "op", chartsDoc("op", rendered), ""},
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
	if want := []string{"agentgateway", "grove", "kubeflow-training-operator", "runai-cluster"}; !slices.Equal(got, want) {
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

const declaredEnabledBy = `component: c
charts:
  - repository: oci://example.com/charts
    chart: c
    sourceVersion: 1.0.0
    launched:
      - image: example.com/c/initc:1.0.0
        source: compiled-in default
      - image: example.com/c/agent:1.0.0
        enabledBy: agent.enabled
        source: AGENT_IMAGE env of the agent operator
      - image: example.com/c/sidecar:1.0.0
        enabledBy:
        source: compiled-in default
    rendered:
      - image: example.com/c/cache:7.2
        enabledBy: cache.enabled
        pins:
          - digest: cache.image.digest
`

func TestParseDeclaredImagesDecodesEnabledBy(t *testing.T) {
	got, err := ParseDeclaredImages("c", []byte(declaredEnabledBy))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	agent, cache, digestPath := "agent.enabled", "cache.enabled", "cache.image.digest"
	want := &DeclaredImages{Component: "c", Charts: []DeclaredChart{{
		Repository: "oci://example.com/charts", Chart: "c", SourceVersion: "1.0.0",
		Launched: []DeclaredImage{
			{Image: "example.com/c/initc:1.0.0", Source: "compiled-in default"},
			{Image: "example.com/c/agent:1.0.0", EnabledBy: &agent, Source: "AGENT_IMAGE env of the agent operator"},
			{Image: "example.com/c/sidecar:1.0.0", Source: "compiled-in default"},
		},
		Rendered: []RenderedImage{
			{Image: "example.com/c/cache:7.2", EnabledBy: &cache, Pins: []*ImagePin{{Digest: &digestPath}}},
		},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDeclaredImages() = %+v, want %+v", got, want)
	}
}

func TestDeclaredImagesLaunchedForKeepsEnabledBy(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(declaredEnabledBy))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	got, err := d.LaunchedFor(DeployedComponent{Type: TypeHelm, Repository: "oci://example.com/charts",
		Chart: "c", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("LaunchedFor() error = %v", err)
	}
	agent := "agent.enabled"
	want := []DeclaredImage{
		{Image: "example.com/c/initc:1.0.0", Source: "compiled-in default"},
		{Image: "example.com/c/agent:1.0.0", EnabledBy: &agent, Source: "AGENT_IMAGE env of the agent operator"},
		{Image: "example.com/c/sidecar:1.0.0", Source: "compiled-in default"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("LaunchedFor() = %+v, want %+v", got, want)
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

func TestDeclaredImagesTemplatedManifestImage(t *testing.T) {
	helperTemplate := strings.Replace(declaredManifests, "        source: HELPER_INIT_IMAGE env",
		"        template: '{{env \"HELPER_INIT_IMAGE\"}}'\n        source: HELPER_INIT_IMAGE env", 1)
	tests := []struct {
		name         string
		file         string
		wantImage    string
		wantOperator string
		wantOK       bool
	}{
		{name: "no template", file: declaredManifests},
		{name: "template on a charts entry", file: `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", template: "{{env \"A\"}}", source: s}]}
`},
		{name: "template on a later manifests entry", file: helperTemplate, wantImage: "example.com/c/helper-init:v1",
			wantOperator: "example.com/c/helper:v1", wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := ParseDeclaredImages("c", []byte(tt.file))
			if err != nil {
				t.Fatalf("ParseDeclaredImages() error = %v", err)
			}
			image, operator, ok := d.TemplatedManifestImage()
			if image != tt.wantImage || operator != tt.wantOperator || ok != tt.wantOK {
				t.Errorf("TemplatedManifestImage() = %q, %q, %v, want %q, %q, %v",
					image, operator, ok, tt.wantImage, tt.wantOperator, tt.wantOK)
			}
		})
	}
}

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
	twoRegistries := func(first, second string) *DeclaredImages {
		t.Helper()
		f, parseErr := ParseDeclaredImages("c", []byte("component: c\nmanifests:\n"+
			"  - {operatorImage: "+first+", launched: [{image: \"a:1\", source: s}]}\n"+
			"  - {operatorImage: "+second+", launched: [{image: \"b:1\", source: s}]}\n"))
		if parseErr != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", parseErr)
		}
		return f
	}
	sameTag := twoRegistries("a.example/c/op:v1", "b.example/c/op:v1")
	runningSecond := twoRegistries("b.example/c/op:v2", "a.example/c/op:v1")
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
		{"no images", d, nil, nil, "its manifests run no container, so no manifests entry can match them"},
		{"another tag of a declared operator", d, []string{"example.com/c/op:v2"}, nil,
			"no entry for operator image example.com/c/op:v2, which its manifests deploy. Add a manifests entry"},
		{"another digest of a declared operator", d, []string{"example.com/c/op:v1@sha256:" + strings.Repeat("0", 64)},
			nil, "no entry for operator image example.com/c/op:v1@sha256:0000"},
		{"another version beside a declared one", d, []string{"example.com/c/helper:v2", op}, nil,
			"no entry for operator image example.com/c/helper:v2"},
		{"another spelling of a declared Docker Hub operator", hub, []string{"docker.io/library/op:1"}, nil,
			"no entry for operator image docker.io/library/op:1"},
		{"repeated images named once, sorted", d, []string{"example.com/c/z:1", "example.com/c/a:1", "example.com/c/z:1"},
			nil, `deploy, ["example.com/c/a:1" "example.com/c/z:1"]`},
		{"image that does not parse beside a declared operator", d, []string{"Bad:Ref:1", op}, []string{op}, ""},
		{"deployed operator image repeated", d, []string{op, op}, []string{op}, ""},
		{"another letter case of a declared operator's registry beside a match", d,
			[]string{"Example.COM/c/helper:v1", op}, nil, "no entry for operator image Example.COM/c/helper:v1"},
		{"malformed digest of a declared operator beside a match", d,
			[]string{"example.com/c/helper:v1@sha256:bad", op}, nil, "no entry for operator image example.com/c/helper:v1@sha256:bad"},
		{"one of two declared versions deployed", versions, []string{"example.com/c/op:v1"},
			[]string{"example.com/c/op:v1"}, ""},
		{"malformed digest of a declared Docker Hub operator under a bare index.docker.io name beside a match", hubPair,
			[]string{"index.docker.io/op:1@sha256:bad", "example.com/c/other:1"}, nil,
			"no entry for operator image index.docker.io/op:1@sha256:bad"},
		{"two extra colons on a declared operator's reference beside a match", d,
			[]string{"example.com/c/helper:v1:x:y", op}, nil, "no entry for operator image example.com/c/helper:v1:x:y"},
		{"colon in place of @ before a declared operator's digest beside a match", d,
			[]string{"example.com/c/helper:sha256:" + testDigest, op}, nil,
			"no entry for operator image example.com/c/helper:sha256:"},
		{"file with only chart entries", chartsOnly, []string{op}, nil,
			"charts entries do not apply to a component that deploys manifests and no chart"},
		{"declared operator at another registry under another tag beside a match", d,
			[]string{"registry.internal/c/helper:v9", op}, nil,
			"its manifests deploy registry.internal/c/helper:v9, the repository of operator image example.com/c/helper:v1 " +
				"at another registry"},
		{"one of two registries declared with the same tag", sameTag,
			[]string{"a.example/c/op:v1"}, []string{"a.example/c/op:v1"}, ""},
		{"path at another registry beside the second of two declared registries running", runningSecond,
			[]string{"a.example/c/op:v1", "mirror.example/c/op:v1"}, []string{"a.example/c/op:v1"}, ""},
		{"declared tag moved to another registry beside another declared tag", versions,
			[]string{"registry.internal/c/op:v1", "example.com/c/op:v2"}, nil,
			"its manifests deploy registry.internal/c/op:v1, the repository of operator image example.com/c/op:v1 " +
				"at another registry"},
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
	values := parse(declaredValues)
	valued := func(version any, chartVersions map[string]string) DeployedComponent {
		return DeployedComponent{Type: TypeManifest, ChartVersions: chartVersions,
			Values: map[string]any{"serving": map[string]any{"version": version}}}
	}
	op := "example.com/c/op:v1@sha256:" + testDigest

	tests := []struct {
		name    string
		d       *DeclaredImages
		c       DeployedComponent
		want    []string // images returned, with the error when wantMsg is set
		wantMsg string   // substring of the error, none when empty
	}{
		{"helm chart entry", charts, DeployedComponent{Type: TypeHelm, Repository: "https://mirror.example.com",
			Chart: "c", Version: "1.0.0", ManifestImages: []string{op}}, []string{"mirror.example.com/c/initc:1.0.0"}, ""},
		{"helm chart with no entry", charts, DeployedComponent{Type: TypeHelm, Repository: "oci://example.com/charts",
			Chart: "c", Version: "9.0.0"}, nil, "no entry for chart oci://example.com/charts c@9.0.0"},
		{"manifest entries of every deployed operator, in file order", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/c/helper:v1", op}},
			[]string{"docker.io/library/alpine:3.10", "example.com/c/helper-init:v1"}, ""},
		{"manifest with no entry", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/x:1"}}, nil,
			"no entry for an operator image among the images its manifests deploy"},
		{"manifest deploying another version of a declared operator", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{"example.com/c/helper:v2", op}}, []string{"docker.io/library/alpine:3.10"},
			"no entry for operator image example.com/c/helper:v2, which its manifests deploy"},
		{"manifest deploying a declared operator from another registry", manifests, DeployedComponent{Type: TypeManifest,
			ManifestImages: []string{op, "registry.internal/c/helper:v1"}}, []string{"docker.io/library/alpine:3.10"},
			"its manifests deploy registry.internal/c/helper:v1"},
		{"manifest that runs no container", manifests, DeployedComponent{Type: TypeManifest}, nil,
			"its manifests run no container"},
		{"value with no entry", values, valued("3.0", map[string]string{"op": "v2.1"}), nil,
			`no entry for "3.0" at serving.version, deployed with op@v2.1. Add a values entry for that value and operator version`},
		{"operator version with no entry", values, valued("1.0", map[string]string{"op": "v3.0"}), nil,
			`no entry for "1.0" at serving.version, deployed with op@v3.0`},
		{"operator component not deployed", values, valued("1.0", nil), nil,
			`no entry for "1.0" at serving.version, deployed with no op chart`},
		{"value that is a map", values, valued(map[string]any{}, map[string]string{"op": "v2.1"}), nil,
			"no entry for a missing or non-scalar value at serving.version"},
		{"value that is a list", values, valued([]string{"1.0"}, map[string]string{"op": "v2.1"}), nil,
			"no entry for a missing or non-scalar value at serving.version"},
		{"absent value", values, DeployedComponent{Type: TypeManifest, ChartVersions: map[string]string{"op": "v2.1"}}, nil,
			"no entry for a missing or non-scalar value at serving.version"},
		{"values entries on a helm chart", values, DeployedComponent{Type: TypeHelm, Repository: "r", Chart: "c", Version: "1"},
			nil, "values entries do not apply to a component that deploys chart r c@1. Replace them with charts entries"},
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
				undeclared := tt.c.Type == TypeManifest && (len(tt.c.ManifestImages) > 0 || tt.d == values)
				if IsUndeclaredOperator(err) != undeclared {
					t.Errorf("IsUndeclaredOperator(%v) = %v, want %v", err, !undeclared, undeclared)
				}
			} else if err != nil {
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

func TestDeclaredImagesValueFor(t *testing.T) {
	d, err := ParseDeclaredImages("c", []byte(declaredValues))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	tests := []struct {
		name          string
		version       any
		chartVersions map[string]string
		want          string
	}{
		{"value and operator version", "1.0", map[string]string{"other": "2.0", "op": "2.1"}, "example.com/c/activator:1.0-1"},
		{"number that prints as the value", int64(2), map[string]string{"op": "v2.1"}, "example.com/c/activator:2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry, err := d.ValueFor(map[string]any{"serving": map[string]any{"version": tt.version}}, tt.chartVersions)
			if err != nil {
				t.Fatalf("ValueFor() error = %v", err)
			}
			if got := entry.Operators[0].Launched[0].Image; got != tt.want {
				t.Errorf("ValueFor() launches %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDeclaredImagesLaunchedForOperators(t *testing.T) {
	const operators = `operators: [{container: m, image: "op:1", launched: []}]`
	tests := []struct {
		name string
		data string
		c    DeployedComponent
	}{
		{"charts entry", chartsDoc("c", operators), DeployedComponent{Type: TypeHelm, Repository: "r", Chart: "c", Version: "1"}},
		{"values entry", declaredValues, DeployedComponent{Type: TypeManifest, ChartVersions: map[string]string{"op": "v2.1"},
			Values: map[string]any{"serving": map[string]any{"version": "2"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := ParseDeclaredImages("c", []byte(tt.data))
			if err != nil {
				t.Fatalf("ParseDeclaredImages() error = %v", err)
			}
			_, err = d.LaunchedFor(tt.c)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "lists its launched images under operators")
		})
	}
}

func TestDeclaredImagesHasChartOperators(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{"flat launched lists", declaredValid, false},
		{"manifests entries", declaredManifests, false},
		{"values entries", declaredValues, false},
		{"operators of a later charts entry", chartsDoc("c", `rendered: [{image: "a:1", pins: [{tag: a.tag}]}]`) +
			`  - {repository: r, chart: c, sourceVersion: "2", operators: [{container: m, image: "op:1", launched: []}]}
`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := ParseDeclaredImages("c", []byte(tt.data))
			if err != nil {
				t.Fatalf("ParseDeclaredImages() error = %v", err)
			}
			if got := d.HasChartOperators(); got != tt.want {
				t.Errorf("HasChartOperators() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDeclaredImagesLookupOfAnotherForm(t *testing.T) {
	parse := func(data string) *DeclaredImages {
		t.Helper()
		d, err := ParseDeclaredImages("c", []byte(data))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	_, valueErr := parse(declaredManifests).ValueFor(nil, nil)
	_, manifestsErr := parse(declaredValues).ManifestsFor([]string{"example.com/x:1"})
	for want, err := range map[string]error{
		"has no values entries":   valueErr,
		"declares values entries": manifestsErr,
	} {
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
		if IsUndeclaredOperator(err) {
			t.Errorf("IsUndeclaredOperator(%v) = true, want false", err)
		}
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
			`component "c": manifests entries do not apply to a component that deploys chart ` +
				`oci://example.com/charts c@1.0.0. Replace them with charts entries for that chart`},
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

// launchedDoc returns an images.yaml whose one charts entry has launched as
// its launched list and rendered, when not empty, as its rendered list, each
// written as a YAML flow sequence.
func launchedDoc(launched, rendered string) string {
	lists := "launched: " + launched
	if rendered != "" {
		lists += ", rendered: " + rendered
	}
	return chartsDoc("c", lists)
}

// chartsDoc returns the images.yaml of component whose one charts entry has
// lists, the fields that hold its images in YAML flow form.
func chartsDoc(component, lists string) string {
	return "component: " + component + "\ncharts:\n  - {repository: r, chart: c, sourceVersion: \"1\", " + lists + "}\n"
}

// launchedManifestDoc returns an images.yaml whose one manifests entry has
// launched as its launched list, written as a YAML flow sequence.
func launchedManifestDoc(launched string) string {
	return "component: c\nmanifests:\n  - {operatorImage: \"op:1\", launched: " + launched + "}\n"
}

func TestParseDeclaredImagesLaunchedPins(t *testing.T) {
	digested := "example.com/a@sha256:" + testDigest
	tests := []struct {
		name    string
		data    string
		wantErr string // substring, empty when valid
	}{
		{"each pin form and a blockedBy", launchedDoc(`[
      {image: "example.com/a:1", pins: [{reference: a.image}], source: s},
      {image: "example.com/b:1", pins: [{digest: b.digest, clearTag: b.tag}], source: s},
      {image: "example.com/c:1", pins: [{digest: c.digest}], source: s},
      {image: "example.com/d:1", pins: [{tag: d.tag}, {tag: e.tag}], source: s},
      {image: "example.com/f:1", blockedBy: "https://github.com/example/f/issues/1", source: s}]`, ""), ""},
		{"neither pins nor blockedBy", launchedDoc(`[{image: "a:1", source: s}]`, ""), ""},
		{"pins and blockedBy with no value", launchedDoc(`[{image: "a:1", pins: null, blockedBy: null, source: s}]`, ""), ""},
		{"pins beside a template", launchedDoc(`[{image: "a:1", template: '{{env "A"}}', pins: [{tag: a.tag}], source: s}]`, ""), ""},
		{"pins beside enabledBy", launchedDoc(`[{image: "a:1", enabledBy: a.enabled, pins: [{tag: a.image.tag}], source: s}]`, ""), ""},
		{"image by digest with neither", launchedDoc(`[{image: "`+digested+`", source: s}]`, ""), ""},
		{"launched and rendered pins that share a prefix", launchedDoc(`[{image: "a:1", pins: [{tag: app.tag}], source: s}]`,
			`[{image: "b:1", pins: [{tag: app.tagOverride}]}]`), ""},
		{"one path in entries of two chart versions", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "a:1", pins: [{tag: a.tag}], source: s}]}
  - {repository: r, chart: c, sourceVersion: "2", rendered: [{image: "a:2", pins: [{tag: a.tag}]}]}
`, ""},
		{"blockedBy on a manifests entry", launchedManifestDoc(`[{image: "a:1", blockedBy: "https://example.com/1", source: s}]`), ""},
		{"image by digest with neither on a manifests entry", launchedManifestDoc(`[{image: "` + digested + `", source: s}]`), ""},
		{"one image in both lists with an identical tag pin", launchedDoc(`[{image: "example.com/a:1", pins: [{tag: a.tag}], source: s}]`,
			`[{image: "example.com/a:1", pins: [{tag: a.tag}]}]`), ""},
		{"one image in both lists with an identical reference pin", launchedDoc(`[{image: "example.com/a:1", pins: [{reference: a.image}], source: s}]`,
			`[{image: "example.com/a:1", pins: [{reference: a.image}]}]`), ""},
		{"one image in both lists with an identical digest pin and clearTag",
			launchedDoc(`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}]}]`), ""},
		{"one image in both lists sharing one of its rendered pins",
			launchedDoc(`[{image: "example.com/a:1", pins: [{tag: b.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{reference: a.image}, {tag: b.tag}]}]`), ""},
		{"one image in both lists sharing one pin and adding another",
			launchedDoc(`[{image: "example.com/a:1", pins: [{tag: a.tag}, {tag: c.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{tag: a.tag}]}]`), ""},

		{"both pins and blockedBy", launchedDoc(`[{image: "a:1", pins: [{tag: a.tag}], blockedBy: "https://example.com/1", source: s}]`, ""),
			`chart r c@1: launched image "a:1" has both pins and blockedBy. Keep one`},
		{"empty pins", launchedDoc(`[{image: "a:1", pins: [], source: s}]`, ""),
			`chart r c@1: launched image "a:1" lists no pins. Give a pin for every chart value that sets the image, ` +
				`or a blockedBy URL when no chart value can pin it`},
		{"empty pins beside a blockedBy", launchedDoc(`[{image: "a:1", pins: [], blockedBy: "https://example.com/1", source: s}]`, ""),
			`chart r c@1: launched image "a:1" has both pins and blockedBy`},
		{"pin with no form", launchedDoc(`[{image: "a:1", pins: [{}], source: s}]`, ""),
			`chart r c@1: launched image "a:1" pin 1 names no form. Give one of reference, digest, sha256Hex or tag`},
		{"null pin", launchedDoc(`[{image: "a:1", pins: [null], source: s}]`, ""),
			`chart r c@1: launched image "a:1" pin 1 names no form`},
		{"pin with several forms", launchedDoc(`[{image: "a:1", pins: [{tag: a.tag, reference: a.image}], source: s}]`, ""),
			`chart r c@1: launched image "a:1" pin 1 names several forms`},
		{"clearTag without digest", launchedDoc(`[{image: "a:1", pins: [{tag: a.tag}, {tag: b.tag, clearTag: b.x}], source: s}]`, ""),
			`chart r c@1: launched image "a:1" pin 2 sets clearTag without digest`},
		{"unknown field on a pin", launchedDoc(`[{image: "a:1", pins: [{repository: a.repo}], source: s}]`, ""),
			"field repository not found"},
		{"malformed path", launchedDoc(`[{image: "a:1", pins: [{tag: "a..tag"}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "a..tag" is not a well-formed dotted path. A path names map keys`},
		{"empty path", launchedDoc(`[{image: "a:1", pins: [{tag: ""}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "" is not a well-formed dotted path`},
		{"path that indexes a list", launchedDoc(`[{image: "a:1", pins: [{tag: "a[0].tag"}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "a[0].tag" is not a well-formed dotted path`},
		{"malformed clearTag path", launchedDoc(`[{image: "a:1", pins: [{digest: a.digest, clearTag: "a.tag."}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "a.tag." is not a well-formed dotted path`},
		{"blockedBy that is not https", launchedDoc(`[{image: "a:1", blockedBy: "http://example.com/1", source: s}]`, ""),
			`chart r c@1: launched image "a:1" blockedBy is not an https URL with a hostname and no credentials`},
		{"empty blockedBy", launchedDoc(`[{image: "a:1", blockedBy: "", source: s}]`, ""),
			`chart r c@1: launched image "a:1" blockedBy is not an https URL with a hostname and no credentials`},
		{"digest pin whose clearTag is its own path", launchedDoc(`[{image: "a:1", pins: [{digest: a.image, clearTag: a.image}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "a.image" overlaps path "a.image", which launched image "a:1" already writes`},
		{"pins on an image by digest", launchedDoc(`[{image: "`+digested+`", pins: [{tag: a.tag}], source: s}]`, ""),
			`chart r c@1: launched image "` + digested + `" is already pinned by digest, so it takes neither pins nor blockedBy`},
		{"blockedBy on an image by tag and digest", launchedDoc(`[{image: "example.com/a:1@sha256:`+testDigest+`", `+
			`blockedBy: "https://example.com/1", source: s}]`, ""),
			`chart r c@1: launched image "example.com/a:1@sha256:` + testDigest + `" is already pinned by digest`},
		{"two launched images at one path", launchedDoc(`[{image: "a:1", pins: [{tag: x.tag}], source: s},
      {image: "b:1", pins: [{tag: x.tag}], source: s}]`, ""),
			`chart r c@1: launched image "b:1": path "x.tag" overlaps path "x.tag", which launched image "a:1" already writes`},
		{"launched pin below another launched pin", launchedDoc(`[{image: "a:1", pins: [{reference: x.image}], source: s},
      {image: "b:1", pins: [{tag: x.image.tag}], source: s}]`, ""),
			`chart r c@1: launched image "b:1": path "x.image.tag" overlaps path "x.image", which launched image "a:1" already writes`},
		{"two pins of one launched image that overlap", launchedDoc(`[{image: "a:1", pins: [{reference: x.image}, {tag: x.image.tag}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "x.image.tag" overlaps path "x.image", which launched image "a:1" already writes`},
		{"launched clearTag at another launched pin", launchedDoc(`[{image: "a:1", pins: [{tag: x.tag}], source: s},
      {image: "b:1", pins: [{digest: y.digest, clearTag: x.tag}], source: s}]`, ""),
			`chart r c@1: launched image "b:1": path "x.tag" overlaps path "x.tag", which launched image "a:1" already writes`},
		{"launched pin equal to a rendered pin", launchedDoc(`[{image: "a:1", pins: [{tag: x.tag}], source: s}]`,
			`[{image: "b:1", pins: [{tag: x.tag}]}]`),
			`chart r c@1: launched image "a:1": path "x.tag" overlaps path "x.tag", which rendered image "b:1" already writes`},
		{"launched pin below a rendered pin", launchedDoc(`[{image: "a:1", pins: [{tag: x.image.tag}], source: s}]`,
			`[{image: "b:1", pins: [{reference: x.image}]}]`),
			`chart r c@1: launched image "a:1": path "x.image.tag" overlaps path "x.image", which rendered image "b:1" already writes`},
		{"launched pin above a rendered pin", launchedDoc(`[{image: "a:1", pins: [{reference: x.image}], source: s}]`,
			`[{image: "b:1", pins: [{tag: x.image.tag}]}]`),
			`chart r c@1: launched image "a:1": path "x.image" overlaps path "x.image.tag", which rendered image "b:1" already writes`},
		{"launched pin at a rendered clearTag", launchedDoc(`[{image: "a:1", pins: [{tag: x.tag}], source: s}]`,
			`[{image: "b:1", pins: [{digest: x.digest, clearTag: x.tag}]}]`),
			`chart r c@1: launched image "a:1": path "x.tag" overlaps path "x.tag", which rendered image "b:1" already writes`},
		{"enabledBy of a launched image at a launched pin", launchedDoc(`[{image: "a:1", pins: [{tag: x.image.tag}], source: s},
      {image: "b:1", enabledBy: x.image.tag, source: s}]`, ""),
			`chart r c@1: launched image "b:1": enabledBy "x.image.tag" overlaps path "x.image.tag", which launched image "a:1" pins, ` +
				`so the pin would overwrite the value that turns the image on`},
		{"enabledBy of a launched image above its own pin", launchedDoc(`[{image: "a:1", enabledBy: x.image, pins: [{tag: x.image.tag}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": enabledBy "x.image" overlaps path "x.image.tag", which launched image "a:1" pins`},
		{"enabledBy of a rendered image below a launched pin", launchedDoc(`[{image: "a:1", pins: [{reference: x.image}], source: s}]`,
			`[{image: "b:1", enabledBy: x.image.enabled, pins: [{tag: b.tag}]}]`),
			`chart r c@1: rendered image "b:1": enabledBy "x.image.enabled" overlaps path "x.image", which launched image "a:1" pins`},
		{"one image in both lists pinned in two forms at one path",
			launchedDoc(`[{image: "example.com/a:1", pins: [{reference: a.image}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{tag: a.image}]}]`),
			`chart r c@1: launched image "example.com/a:1": path "a.image" overlaps path "a.image", which rendered image ` +
				`"example.com/a:1" already writes`},
		{"one image in both lists with clearTag on the launched pin only",
			launchedDoc(`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{digest: a.digest}]}]`),
			`chart r c@1: launched image "example.com/a:1": path "a.digest" overlaps path "a.digest", which rendered image`},
		{"one image in both lists with clearTag on the rendered pin only",
			launchedDoc(`[{image: "example.com/a:1", pins: [{digest: a.digest}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}]}]`),
			`chart r c@1: launched image "example.com/a:1": path "a.digest" overlaps path "a.digest", which rendered image`},
		{"one image in both lists with different clearTag paths",
			launchedDoc(`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.version}]}]`),
			`chart r c@1: launched image "example.com/a:1": path "a.digest" overlaps path "a.digest", which rendered image`},
		{"one image in both lists with a launched pin below the rendered pin",
			launchedDoc(`[{image: "example.com/a:1", pins: [{tag: a.image.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{reference: a.image}]}]`),
			`chart r c@1: launched image "example.com/a:1": path "a.image.tag" overlaps path "a.image", which rendered image`},
		{"one image spelled two ways in the two lists",
			launchedDoc(`[{image: "nginx:1.27", pins: [{tag: a.tag}], source: s}]`,
				`[{image: "docker.io/library/nginx:1.27", pins: [{tag: a.tag}]}]`),
			`chart r c@1: launched image "nginx:1.27": path "a.tag" overlaps path "a.tag", which rendered image ` +
				`"docker.io/library/nginx:1.27" already writes`},
		{"another launched image at a path one image shares across both lists",
			launchedDoc(`[{image: "example.com/a:1", pins: [{tag: a.tag}], source: s}, {image: "example.com/b:1", pins: [{tag: a.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{tag: a.tag}]}]`),
			`chart r c@1: launched image "example.com/b:1": path "a.tag" overlaps path "a.tag", which launched image ` +
				`"example.com/a:1" already writes`},
		{"a launched pin below a path one image shares across both lists",
			launchedDoc(`[{image: "example.com/a:1", pins: [{reference: a.image}], source: s}, {image: "example.com/b:1", pins: [{tag: a.image.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{reference: a.image}]}]`),
			`chart r c@1: launched image "example.com/b:1": path "a.image.tag" overlaps path "a.image", which launched image ` +
				`"example.com/a:1" already writes`},
		{"another launched image before the shared launched copy of a path",
			launchedDoc(`[{image: "example.com/b:1", pins: [{tag: a.tag}], source: s}, {image: "example.com/a:1", pins: [{tag: a.tag}], source: s}]`,
				`[{image: "example.com/a:1", pins: [{tag: a.tag}]}]`),
			`chart r c@1: launched image "example.com/b:1": path "a.tag" overlaps path "a.tag", which rendered image ` +
				`"example.com/a:1" already writes`},
		{"one launched image behind two values sharing a pin", launchedDoc(`[
      {image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}], source: s},
      {image: "a:1", enabledBy: y.enabled, pins: [{tag: a.tag}], source: s}]`, ""), ""},
		{"one launched image behind two values in two forms at one path", launchedDoc(`[
      {image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}], source: s},
      {image: "a:1", enabledBy: y.enabled, pins: [{digest: a.tag}], source: s}]`, ""),
			`chart r c@1: launched image "a:1" with enabledBy "y.enabled": path "a.tag" overlaps path "a.tag", ` +
				`which launched image "a:1" with enabledBy "x.enabled" already writes`},
		{"one launched image with the same pin twice", launchedDoc(`[{image: "a:1", pins: [{tag: a.tag}, {tag: a.tag}], source: s}]`, ""),
			`chart r c@1: launched image "a:1": path "a.tag" overlaps path "a.tag", which launched image "a:1" already writes`},
		{"enabledBy at a path one image shares across both lists",
			launchedDoc(`[{image: "example.com/a:1", pins: [{tag: a.tag}], source: s}, {image: "example.com/b:1", enabledBy: a.tag, source: s}]`,
				`[{image: "example.com/a:1", pins: [{tag: a.tag}]}]`),
			`chart r c@1: launched image "example.com/b:1": enabledBy "a.tag" overlaps path "a.tag", which rendered image "example.com/a:1" pins`},

		{"pins on a manifests entry", launchedManifestDoc(`[{image: "a:1", pins: [{tag: a.tag}], source: s}]`),
			`operator image op:1: launched image "a:1" has pins, which a manifests entry does not take. Set the reference ` +
				`by digest in the vendored manifest, after which the item is declared by digest and takes neither pins nor ` +
				`blockedBy, or give a blockedBy URL when the manifest cannot set the reference`},
		{"empty pins on a manifests entry", launchedManifestDoc(`[{image: "a:1", pins: [], source: s}]`),
			`operator image op:1: launched image "a:1" has pins, which a manifests entry does not take`},
		{"pins and blockedBy on a manifests entry",
			launchedManifestDoc(`[{image: "a:1", pins: [{tag: a.tag}], blockedBy: "https://example.com/1", source: s}]`),
			`operator image op:1: launched image "a:1" has pins, which a manifests entry does not take`},
		{"blockedBy that is not https on a manifests entry",
			launchedManifestDoc(`[{image: "a:1", blockedBy: "example.com/1", source: s}]`),
			`operator image op:1: launched image "a:1" blockedBy is not an https URL with a hostname and no credentials`},
		{"empty blockedBy on a manifests entry", launchedManifestDoc(`[{image: "a:1", blockedBy: "", source: s}]`),
			`operator image op:1: launched image "a:1" blockedBy is not an https URL with a hostname and no credentials`},
		{"pins on an image by digest on a manifests entry",
			launchedManifestDoc(`[{image: "` + digested + `", pins: [{tag: a.tag}], source: s}]`),
			`operator image op:1: launched image "` + digested + `" is already pinned by digest, so it takes neither ` +
				`pins nor blockedBy`},
		{"blockedBy on a malformed reference with a digest",
			launchedDoc(`[{image: "example.com/a@sha256:short", blockedBy: "https://example.com/1", source: s}]`, ""),
			`chart r c@1: image "example.com/a@sha256:short"`},
		{"pins on a malformed reference with a digest on a manifests entry",
			launchedManifestDoc(`[{image: "example.com/a@sha256:short", pins: [{tag: a.tag}], source: s}]`),
			`operator image op:1: image "example.com/a@sha256:short"`},
		{"blockedBy on an image by digest on a manifests entry",
			launchedManifestDoc(`[{image: "` + digested + `", blockedBy: "https://example.com/1", source: s}]`),
			`operator image op:1: launched image "` + digested + `" is already pinned by digest, so it takes neither ` +
				`pins nor blockedBy`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDeclaredImages("c", []byte(tt.data))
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

func TestParseDeclaredImagesLaunchedBlockedByHidesCredentials(t *testing.T) {
	tests := []struct {
		name      string
		blockedBy string
		secrets   []string // must not appear in the error
	}{
		{"user and password", "https://user:pass@github.com/example/a/issues/1", []string{"user", "pass"}},
		{"token as the user", "https://ghp_s3cr3tT0ken@github.com/example/a/issues/1", []string{"ghp_s3cr3tT0ken"}},
		{"token in the query of an http URL", "http://github.com/example/a/issues/1?token=s3cr3t",
			[]string{"s3cr3t", "github.com/example"}},
		{"credentials with no scheme", "user:s3cr3t@github.com/example/a/issues/1", []string{"user", "s3cr3t"}},
	}
	docs := []struct {
		name string
		doc  func(launched string) string
		want string
	}{
		{"charts entry", func(l string) string { return launchedDoc(l, "") }, `chart r c@1`},
		{"manifests entry", launchedManifestDoc, `operator image op:1`},
	}
	for _, d := range docs {
		for _, tt := range tests {
			t.Run(d.name+"/"+tt.name, func(t *testing.T) {
				_, err := ParseDeclaredImages("c", []byte(d.doc(`[{image: "a:1", blockedBy: "`+tt.blockedBy+`", source: s}]`)))
				want := `[INVALID_REQUEST] declared images of component "c": ` + d.want + `: launched image "a:1" ` +
					`blockedBy is not an https URL with a hostname and no credentials`
				if err == nil {
					t.Fatal("ParseDeclaredImages() error = nil, want a rejected blockedBy")
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if err.Error() != want {
					t.Errorf("error = %q, want %q", err, want)
				}
				for _, s := range tt.secrets {
					if strings.Contains(err.Error(), s) {
						t.Errorf("error %q contains %q", err, s)
					}
				}
			})
		}
	}
}

func TestParseDeclaredImagesDecodesLaunchedPins(t *testing.T) {
	got, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - repository: r
    chart: c
    sourceVersion: "1"
    launched:
      - image: example.com/a:1
        template: '{{env "A"}}'
        source: s
        pins:
          - reference: a.image
      - image: example.com/b:1
        source: s
        pins:
          - digest: b.digest
            clearTag: b.tag
          - tag: c.tag
      - image: example.com/d:1
        source: s
        blockedBy: https://example.com/d/1
      - image: example.com/e:1
        source: s
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	want := []DeclaredImage{
		{Image: "example.com/a:1", Template: `{{env "A"}}`, Source: "s", Pins: []*ImagePin{{Reference: new("a.image")}}},
		{Image: "example.com/b:1", Source: "s", Pins: []*ImagePin{
			{Digest: new("b.digest"), ClearTag: new("b.tag")}, {Tag: new("c.tag")},
		}},
		{Image: "example.com/d:1", Source: "s", BlockedBy: new("https://example.com/d/1")},
		{Image: "example.com/e:1", Source: "s"},
	}
	if !reflect.DeepEqual(got.Charts[0].Launched, want) {
		t.Errorf("Launched = %+v, want %+v", got.Charts[0].Launched, want)
	}

	got, err = ParseDeclaredImages("c", []byte(launchedManifestDoc(`[{image: "a:1", blockedBy: "https://example.com/1", source: s}]`)))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	if b := got.Manifests[0].Launched[0].BlockedBy; b == nil || *b != "https://example.com/1" {
		t.Errorf("manifests entry BlockedBy = %v, want https://example.com/1", b)
	}
}

func TestDeclaredImagePinnableImage(t *testing.T) {
	item := DeclaredImage{Image: "example.com/a:1", Template: `{{env "A"}}`, Source: "s", EnabledBy: new("a.enabled"),
		Pins: []*ImagePin{{Tag: new("a.tag")}}, BlockedBy: new("https://example.com/1")}
	want := PinnableImage{Image: "example.com/a:1", Pins: []*ImagePin{{Tag: new("a.tag")}},
		BlockedBy: new("https://example.com/1"), EnabledBy: new("a.enabled")}
	if got := item.PinnableImage(); !reflect.DeepEqual(got, want) {
		t.Errorf("PinnableImage() = %+v, want %+v", got, want)
	}
}

func TestParseDeclaredImagesSharedPinValues(t *testing.T) {
	dgst := "sha256:" + strings.Repeat("1", 64)
	for _, pin := range []string{`{reference: a.image}`, `{digest: a.digest}`, `{digest: a.digest, clearTag: a.tag}`, `{tag: a.tag}`} {
		t.Run(pin, func(t *testing.T) {
			got, err := ParseDeclaredImages("c", []byte(launchedDoc(
				`[{image: "example.com/a:1", pins: [`+pin+`], source: s}]`,
				`[{image: "example.com/a:1", pins: [`+pin+`]}]`)))
			if err != nil {
				t.Fatalf("ParseDeclaredImages() error = %v", err)
			}
			launched := got.Charts[0].Launched[0].PinnableImage().PinValues(dgst)
			rendered := got.Charts[0].Rendered[0].PinnableImage().PinValues(dgst)
			if len(launched) == 0 || !maps.Equal(launched, rendered) {
				t.Errorf("launched PinValues() = %#v, rendered PinValues() = %#v, want equal and not empty", launched, rendered)
			}
		})
	}
}

func TestSharedPin(t *testing.T) {
	pin := &ImagePin{Digest: new("a.digest"), ClearTag: new("a.tag")}
	a := itemKey{image: "example.com/a:1"}
	launched := writtenPath{path: "a.digest", pin: pin, label: launchedLabel, itemKey: a}
	tests := []struct {
		name string
		b    writtenPath
		want bool
	}{
		{"same path, image and an equal pin in the other list",
			writtenPath{path: "a.digest", pin: &ImagePin{Digest: new("a.digest"), ClearTag: new("a.tag")}, label: renderedLabel,
				itemKey: a}, true},
		{"another path of the same pin",
			writtenPath{path: "a.tag", pin: pin, label: renderedLabel, itemKey: a}, false},
		{"same item", writtenPath{path: "a.digest", pin: pin, label: launchedLabel, itemKey: a}, false},
		{"another image", writtenPath{path: "a.digest", pin: pin, label: renderedLabel,
			itemKey: itemKey{image: "example.com/b:1"}}, false},
		{"another pin", writtenPath{path: "a.digest", pin: &ImagePin{Digest: new("a.digest")}, label: renderedLabel,
			itemKey: a}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sharedPin(launched, tt.b); got != tt.want {
				t.Errorf("sharedPin() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseDeclaredImagesOperators(t *testing.T) {
	block := func(container, image, launched string) string {
		return "{container: " + container + ", image: " + strconv.Quote(image) + ", launched: " + launched + "}"
	}
	operators := func(blocks ...string) string { return chartsDoc("c", "operators: ["+strings.Join(blocks, ", ")+"]") }
	const pinned = `[{image: "a:1", pins: [{tag: a.tag}], source: s}]`
	digest := func(c string) string { return "@sha256:" + strings.Repeat(c, 64) }
	tests := []struct {
		name    string
		data    string
		wantErr string // substring, empty when valid
	}{
		{"operators beside a rendered list", chartsDoc("c", `operators: [`+block("m", "op:1", pinned)+
			`], rendered: [{image: "b:1", pins: [{tag: b.tag}]}]`), ""},
		{"operator that launches nothing", operators(block("m", "op:1", "[]")), ""},
		{"launched with no value beside operators", chartsDoc("c", `launched: , operators: [`+block("m", "op:1", "[]")+`]`), ""},
		{"operators with no value", chartsDoc("c", `operators: , rendered: [{image: "b:1", pins: [{tag: b.tag}]}]`), ""},
		{"operators in one entry and rendered images in another", operators(block("m", "op:1", "[]")) +
			`  - {repository: r, chart: c, sourceVersion: "2", rendered: [{image: "b:1", pins: [{tag: b.tag}]}]}
`, ""},
		{"one container at two builds", operators(block("m", "op:1", "[]"), block("m", "op:2", "[]")), ""},
		{"one container at two digests of a tag",
			operators(block("m", "op:1"+digest("a"), "[]"), block("m", "op:1"+digest("b"), "[]")), ""},
		{"one build in two containers", operators(block("m", "op:1", "[]"), block("n", "op:1", "[]")), ""},
		{"one item in two operators with an identical pin", operators(block("m", "op:1", pinned), block("n", "op:1", pinned)), ""},
		{"one item in two builds of a container with an identical pin",
			operators(block("m", "op:1", pinned), block("m", "op:2", pinned)), ""},

		{"operators on a manifests entry",
			"component: c\nmanifests:\n  - {operatorImage: \"op:1\", operators: [" + block("m", "op:1", "[]") + "]}\n",
			"field operators not found"},
		{"operators beside a launched list in one entry",
			chartsDoc("c", `launched: [{image: "a:1", source: s}], operators: [`+block("m", "op:1", "[]")+`]`),
			"chart r c@1 has a launched list in a file that uses operators. Keep one form in the file"},
		{"operators beside an empty launched list", chartsDoc("c", `launched: [], operators: [`+block("m", "op:1", "[]")+`]`),
			"chart r c@1 has a launched list in a file that uses operators"},
		{"operators in one entry and a launched list in another", operators(block("m", "op:1", "[]")) +
			`  - {repository: r, chart: c, sourceVersion: "2", launched: [{image: "a:1", source: s}]}
`, "chart r c@2 has a launched list in a file that uses operators"},
		{"empty operators", chartsDoc("c", `operators: [], rendered: [{image: "b:1", pins: [{tag: b.tag}]}]`),
			"chart r c@1: operators is empty. List at least one operator"},
		{"operator without a container", operators(block("m", "op:1", "[]"), `{image: "op:1", launched: []}`),
			"chart r c@1: operator 2 needs container and image"},
		{"operator without an image", operators(`{container: m, launched: []}`),
			"chart r c@1: operator 1 needs container and image"},
		{"container that is not a container name", operators(block("Manager", "op:1", "[]")),
			`chart r c@1: operator 1 container is not a valid container name: `},
		{"operator image with no tag", operators(block("m", "example.com/op", "[]")),
			"chart r c@1: operator 1 image is not a valid reference with a tag or digest"},
		{"operator image that does not parse", operators(block("m", "https://user:fake@example.com/op:1", "[]")),
			"chart r c@1: operator 1 image is not a valid reference with a tag or digest"},
		{"operator without a launched list", operators(`{container: m, image: "op:1"}`),
			`chart r c@1: operator "m" (op:1) has no launched list. List the images it launches, or write launched: [] ` +
				`when it launches none`},
		{"unknown field on an operator", operators(`{container: m, image: "op:1", launched: [], rendered: []}`),
			"field rendered not found"},
		{"one build of a container at two registries",
			operators(block("m", "example.com/x/op:1", "[]"), block("m", "registry.internal/op:1", "[]")),
			`chart r c@1: operator "m" (example.com/x/op:1) and operator "m" (registry.internal/op:1) count as the same build. ` +
				"Keep one, or name each by digest when they are two builds"},
		{"one item twice in an operator", operators(block("m", "op:1", `[{image: "a:1", source: s}, {image: "a:1", source: t}]`)),
			`chart r c@1: operator "m" (op:1) lists image "a:1" twice`},
		{"two images of two operators at one path",
			operators(block("m", "op:1", pinned), block("n", "op:1", `[{image: "b:1", pins: [{tag: a.tag}], source: s}]`)),
			`chart r c@1: operator "n" (op:1) launched image "b:1": path "a.tag" overlaps path "a.tag", which operator "m" ` +
				`(op:1) launched image "a:1" already writes`},
		{"pins and blockedBy on an item of an operator", operators(block("m", "op:1",
			`[{image: "a:1", pins: [{tag: a.tag}], blockedBy: "https://example.com/1", source: s}]`)),
			`chart r c@1: operator "m" (op:1) launched image "a:1" has both`},
		{"malformed pin path on an item of an operator", operators(block("m", "op:1", `[{image: "a:1", pins: [{tag: "a[0]"}], source: s}]`)),
			`chart r c@1: operator "m" (op:1) launched image "a:1": path "a[0]" is not a well-formed dotted path`},
		{"enabledBy at a pin path of another operator",
			operators(block("m", "op:1", `[{image: "b:1", enabledBy: a.tag, source: s}]`), block("n", "op:1", pinned)),
			`chart r c@1: operator "m" (op:1) launched image "b:1": enabledBy "a.tag" overlaps path "a.tag", which operator ` +
				`"n" (op:1) launched image "a:1" pins`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDeclaredImages("c", []byte(tt.data))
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
