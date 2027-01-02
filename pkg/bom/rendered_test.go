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
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// renderedDoc returns an images.yaml whose one entry has rendered as its
// rendered list, written as a YAML flow sequence.
func renderedDoc(rendered string) string {
	return "component: c\ncharts:\n  - {repository: r, chart: c, sourceVersion: \"1\", rendered: " + rendered + "}\n"
}

func TestParseDeclaredImagesRendered(t *testing.T) {
	deep := strings.Repeat("a.", 100000) + "image"
	tests := []struct {
		name    string
		data    string
		wantErr string // substring, empty when valid
	}{
		{"entry with rendered only", renderedDoc(`[
      {image: "example.com/a:1", pins: [{reference: a.image}]},
      {image: "example.com/b:1", pins: [{digest: b.digest, clearTag: b.tag}]},
      {image: "example.com/c:1", pins: [{digest: c.digest}]},
      {image: "example.com/g:1", pins: [{sha256Hex: g.sha}]},
      {image: "example.com/d:1", pins: [{tag: d.tag}]},
      {image: "example.com/e:1", blockedBy: "https://github.com/example/e/issues/1"}]`), ""},
		{"entry with launched and rendered", `component: c
charts:
  - repository: r
    chart: c
    sourceVersion: "1"
    launched: [{image: "example.com/l:1", source: s}]
    rendered: [{image: "example.com/a:1", pins: [{tag: a.tag}]}]
`, ""},
		{"entry with launched and an empty rendered list", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", launched: [{image: "example.com/l:1", source: s}], rendered: []}
`, ""},
		{"sibling paths that share a prefix",
			renderedDoc(`[{image: "a:1", pins: [{tag: app.tag}]}, {image: "b:1", pins: [{tag: app.tagOverride}]}]`), ""},
		{"one path in entries of two chart versions", `component: c
charts:
  - {repository: r, chart: c, sourceVersion: "1", rendered: [{image: "a:1", pins: [{tag: a.tag}]}]}
  - {repository: r, chart: c, sourceVersion: "2", rendered: [{image: "a:2", pins: [{tag: a.tag}]}]}
`, ""},
		{"one image at three tag paths", renderedDoc(`[{image: "alpine:3.23.3", pins: [
      {tag: controller.logfile.image.tag},
      {tag: loginsets.slinky.initconf.image.tag},
      {tag: nodesets.slinky.logfile.image.tag}]}]`), ""},
		{"one image with two forms",
			renderedDoc(`[{image: "example.com/a:1", pins: [{reference: a.image}, {digest: b.image.digest, clearTag: b.image.tag}]}]`), ""},
		{"enabledBy on an item with pins", renderedDoc(`[{image: "a:1", enabledBy: a.enabled, pins: [{tag: a.image.tag}]}]`), ""},
		{"enabledBy on an item with blockedBy",
			renderedDoc(`[{image: "a:1", enabledBy: a.enabled, blockedBy: "https://example.com/1"}]`), ""},
		{"two items behind one value", renderedDoc(`[{image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}]}, ` +
			`{image: "b:1", enabledBy: x.enabled, blockedBy: "https://example.com/1"}]`), ""},
		{"rendered image twice behind two values", renderedDoc(`[{image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}]}, ` +
			`{image: "a:1", enabledBy: y.enabled, pins: [{tag: b.tag}]}]`), ""},
		{"rendered image twice behind one value", renderedDoc(`[{image: "nginx:1", enabledBy: x.enabled, pins: [{tag: a.tag}]}, ` +
			`{image: "docker.io/library/nginx:1", enabledBy: x.enabled, pins: [{tag: b.tag}]}]`),
			`chart r c@1 lists rendered image "docker.io/library/nginx:1" with enabledBy "x.enabled" twice`},
		{"rendered image with and without a gate sharing a pin", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}]}, ` +
			`{image: "a:1", enabledBy: x.enabled, pins: [{tag: a.tag}, {tag: b.tag}]}]`), ""},
		{"rendered image spelled two ways behind two values at one path",
			renderedDoc(`[{image: "nginx:1", enabledBy: x.enabled, pins: [{reference: a.image}]}, ` +
				`{image: "docker.io/library/nginx:1", enabledBy: y.enabled, pins: [{reference: a.image}]}]`),
			`rendered image "docker.io/library/nginx:1" with enabledBy "y.enabled": path "a.image" overlaps path "a.image"`},
		{"two tags of one image", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}]}, {image: "a:2", pins: [{tag: b.tag}]}]`), ""},
		{"enabledBy sharing a prefix with a pin path",
			renderedDoc(`[{image: "a:1", enabledBy: a.imageEnabled, pins: [{reference: a.image}]}]`), ""},
		{"enabledBy with neither pins nor blockedBy", renderedDoc(`[{image: "a:1", enabledBy: a.enabled}]`),
			"needs pins, or a blockedBy URL"},
		{"enabledBy with both pins and blockedBy",
			renderedDoc(`[{image: "a:1", enabledBy: a.enabled, pins: [{tag: a.tag}], blockedBy: "https://example.com/1"}]`),
			"has both pins and blockedBy"},
		{"empty enabledBy", renderedDoc(`[{image: "a:1", enabledBy: "", pins: [{tag: a.tag}]}]`),
			`chart r c@1: rendered image "a:1" has an empty enabledBy. Name the chart value that turns it on, ` +
				`or remove the key`},
		{"empty enabledBy with blockedBy", renderedDoc(`[{image: "a:1", enabledBy: "", blockedBy: "https://example.com/1"}]`),
			`rendered image "a:1" has an empty enabledBy`},
		{"malformed enabledBy", renderedDoc(`[{image: "a:1", enabledBy: "a.enabled.", pins: [{tag: a.tag}]}]`),
			`chart r c@1: rendered image "a:1": enabledBy "a.enabled." is not a well-formed dotted path. A path ` +
				`names map keys separated by dots`},
		{"enabledBy with an escaped dot", renderedDoc(`[{image: "a:1", enabledBy: 'a\.enabled', pins: [{tag: a.tag}]}]`),
			`enabledBy "a\\.enabled" is not a well-formed dotted path`},
		{"enabledBy equal to its own pin path", renderedDoc(`[{image: "a:1", enabledBy: a.tag, pins: [{tag: a.tag}]}]`),
			`chart r c@1: rendered image "a:1": enabledBy "a.tag" overlaps path "a.tag", which rendered image "a:1" ` +
				`pins, so the pin would overwrite the value that turns the image on`},
		{"enabledBy above its own pin path", renderedDoc(`[{image: "a:1", enabledBy: a.image, pins: [{tag: a.image.tag}]}]`),
			`rendered image "a:1": enabledBy "a.image" overlaps path "a.image.tag", which rendered image "a:1" pins`},
		{"enabledBy below its own pin path",
			renderedDoc(`[{image: "a:1", enabledBy: a.image.enabled, pins: [{reference: a.image}]}]`),
			`rendered image "a:1": enabledBy "a.image.enabled" overlaps path "a.image", which rendered image "a:1" pins`},
		{"enabledBy equal to another item's pin path",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.tag}]}, {image: "b:1", enabledBy: x.tag, pins: [{tag: b.tag}]}]`),
			`rendered image "b:1": enabledBy "x.tag" overlaps path "x.tag", which rendered image "a:1" pins`},
		{"enabledBy above a later item's pin path",
			renderedDoc(`[{image: "a:1", enabledBy: x, blockedBy: "https://example.com/1"}, {image: "b:1", pins: [{tag: x.tag}]}]`),
			`rendered image "a:1": enabledBy "x" overlaps path "x.tag", which rendered image "b:1" pins`},
		{"enabledBy equal to another item's clearTag path",
			renderedDoc(`[{image: "a:1", pins: [{digest: a.digest, clearTag: a.tag}]}, ` +
				`{image: "b:1", enabledBy: a.tag, blockedBy: "https://example.com/1"}]`),
			`rendered image "b:1": enabledBy "a.tag" overlaps path "a.tag", which rendered image "a:1" pins`},
		{"enabledBy on a pin", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag, enabledBy: a.enabled}]}]`),
			"field enabledBy not found"},
		{"both pins and blockedBy",
			renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}], blockedBy: "https://example.com/1"}]`),
			"has both pins and blockedBy"},
		{"pins and an empty blockedBy", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}], blockedBy: ""}]`),
			"has both pins and blockedBy"},
		{"empty pins and a blockedBy", renderedDoc(`[{image: "a:1", pins: [], blockedBy: "https://example.com/1"}]`),
			"has both pins and blockedBy"},
		{"empty blockedBy", renderedDoc(`[{image: "a:1", blockedBy: ""}]`), `blockedBy is not an https URL`},
		{"neither pins nor blockedBy", renderedDoc(`[{image: "a:1"}]`), "needs pins, or a blockedBy URL"},
		{"null pins", renderedDoc(`[{image: "a:1", pins: null}]`), "needs pins, or a blockedBy URL"},
		{"empty pins", renderedDoc(`[{image: "a:1", pins: []}]`), "lists no pins"},
		{"single pin mapping instead of a list", renderedDoc(`[{image: "a:1", pins: {tag: a.tag}}]`),
			"cannot unmarshal !!map into []*bom.ImagePin"},
		{"singular pin key", renderedDoc(`[{image: "a:1", pin: {tag: a.tag}}]`), "field pin not found"},
		{"pin with no form", renderedDoc(`[{image: "a:1", pins: [{}]}]`), "pin 1 names no form"},
		{"null pin", renderedDoc(`[{image: "a:1", pins: [null]}]`), "pin 1 names no form"},
		{"null pin after a valid one", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}, null]}]`), "pin 2 names no form"},
		{"empty pin entry in a block list", `component: c
charts:
  - repository: r
    chart: c
    sourceVersion: "1"
    rendered:
      - image: a:1
        pins:
          - tag: a.tag
          -
`, "pin 2 names no form"},
		{"second pin with no form", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}, {}]}]`), "pin 2 names no form"},
		{"pin with only clearTag", renderedDoc(`[{image: "a:1", pins: [{clearTag: a.tag}]}]`), "pin 1 names no form"},
		{"pin with two forms", renderedDoc(`[{image: "a:1", pins: [{reference: a.image, tag: a.tag}]}]`),
			"pin 1 names several forms"},
		{"pin with three forms", renderedDoc(`[{image: "a:1", pins: [{reference: a.image, digest: a.digest, tag: a.tag}]}]`),
			"pin 1 names several forms"},
		{"clearTag with sha256Hex", renderedDoc(`[{image: "a:1", pins: [{sha256Hex: a.sha, clearTag: a.tag}]}]`),
			"pin 1 sets clearTag without digest"},
		{"clearTag with tag", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag, clearTag: a.other}]}]`),
			"pin 1 sets clearTag without digest"},
		{"clearTag with reference", renderedDoc(`[{image: "a:1", pins: [{reference: a.image, clearTag: a.tag}]}]`),
			"pin 1 sets clearTag without digest"},
		{"unknown pin key", renderedDoc(`[{image: "a:1", pins: [{path: a.tag}]}]`), "field path not found"},
		{"path repeated within one item", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}, {tag: a.tag}]}]`),
			`path "a.tag" overlaps path "a.tag"`},
		{"repeated path before a malformed item",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.tag}, {tag: x.tag}]}, {image: "b:1", pins: [{tag: "b. .tag"}]}]`),
			`path "x.tag" overlaps path "x.tag"`},
		{"nested paths within one item", renderedDoc(`[{image: "a:1", pins: [{reference: a.image}, {tag: a.image.tag}]}]`),
			`path "a.image.tag" overlaps path "a.image"`},
		{"second pin path on another item's path",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.tag}]}, {image: "b:1", pins: [{tag: b.tag}, {tag: x.tag}]}]`),
			`path "x.tag" overlaps path "x.tag"`},
		{"unknown item key", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}], source: s}]`), "field source not found"},
		{"empty path", renderedDoc(`[{image: "a:1", pins: [{reference: ""}]}]`), `path "" is not a well-formed dotted path`},
		{"empty clearTag path", renderedDoc(`[{image: "a:1", pins: [{digest: a.digest, clearTag: ""}]}]`),
			`path "" is not a well-formed dotted path`},
		{"leading dot", renderedDoc(`[{image: "a:1", pins: [{tag: .a.tag}]}]`), `path ".a.tag" is not a well-formed`},
		{"trailing dot", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag.}]}]`), `path "a.tag." is not a well-formed`},
		{"empty segment", renderedDoc(`[{image: "a:1", pins: [{tag: a..tag}]}]`), `path "a..tag" is not a well-formed`},
		{"whitespace in a path", renderedDoc(`[{image: "a:1", pins: [{tag: "a. .tag"}]}]`), `path "a. .tag" is not a well-formed`},
		{"list index in the middle of a path", renderedDoc(`[{image: "a:1", pins: [{tag: "workers[0].image.tag"}]}]`),
			`path "workers[0].image.tag" is not a well-formed dotted path. A path names map keys separated by ` +
				`dots, with no empty segment and no whitespace, bracket or backslash, so it cannot index a list or ` +
				`escape a dot`},
		{"list index at the end of a path", renderedDoc(`[{image: "a:1", pins: [{reference: "images[1]"}]}]`),
			`path "images[1]" is not a well-formed`},
		{"escaped dot", renderedDoc(`[{image: "a:1", pins: [{tag: 'a\.b.tag'}]}]`), `path "a\\.b.tag" is not a well-formed`},
		{"duplicate image", renderedDoc(`[{image: "a:1", pins: [{tag: a.tag}]}, {image: "a:1", pins: [{tag: b.tag}]}]`),
			`lists rendered image "a:1" twice`},
		{"duplicate image in another spelling",
			renderedDoc(`[{image: "nginx:1", pins: [{tag: a.tag}]}, {image: "docker.io/library/nginx:1", pins: [{tag: b.tag}]}]`),
			`lists rendered image "docker.io/library/nginx:1" twice`},
		{"same path in two items", renderedDoc(`[{image: "a:1", pins: [{tag: x.tag}]}, {image: "b:1", pins: [{digest: x.tag}]}]`),
			`path "x.tag" overlaps path "x.tag"`},
		{"nested paths in two items",
			renderedDoc(`[{image: "a:1", pins: [{reference: x.image}]}, {image: "b:1", pins: [{tag: x.image.tag}]}]`),
			`path "x.image.tag" overlaps path "x.image"`},
		{"path two levels below another item's path",
			renderedDoc(`[{image: "a:1", pins: [{reference: x.image}]}, {image: "b:1", pins: [{tag: x.image.sidecar.tag}]}]`),
			`path "x.image.sidecar.tag" overlaps path "x.image"`},
		{"path two levels above another item's path",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.image.sidecar.tag}]}, {image: "b:1", pins: [{reference: x.image}]}]`),
			`path "x.image" overlaps path "x.image.sidecar.tag"`},
		{"nested paths in two items, child first",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.image.tag}]}, {image: "b:1", pins: [{reference: x.image}]}]`),
			`rendered image "b:1": path "x.image" overlaps path "x.image.tag"`},
		{"path below another with a path between them in byte order",
			renderedDoc(`[{image: "a:1", pins: [{reference: a.b}]}, {image: "b:1", pins: [{tag: a.b-c}]}, ` +
				`{image: "c:1", pins: [{tag: a.b.c}]}]`),
			`rendered image "c:1": path "a.b.c" overlaps path "a.b"`},
		{"path below another with a path between them in byte order, listed last",
			renderedDoc(`[{image: "a:1", pins: [{reference: a.b}]}, {image: "b:1", pins: [{tag: a.b.c}]}, ` +
				`{image: "c:1", pins: [{tag: a.b-c}]}]`),
			`path "a.b.c" overlaps path "a.b"`},
		{"deep sibling paths", renderedDoc(`[{image: "a:1", pins: [{tag: ` + deep + `.tag}, {tag: ` + deep + `.x}]}]`), ""},
		{"deep nested paths", renderedDoc(`[{image: "a:1", pins: [{reference: ` + deep + `}, {tag: ` + deep + `.tag}]}]`),
			`overlaps path "` + deep + `"`},
		{"clearTag on its own digest path", renderedDoc(`[{image: "a:1", pins: [{digest: a.d, clearTag: a.d}]}]`),
			`path "a.d" overlaps path "a.d"`},
		{"clearTag under its own digest path", renderedDoc(`[{image: "a:1", pins: [{digest: a.d, clearTag: a.d.tag}]}]`),
			`path "a.d.tag" overlaps path "a.d"`},
		{"clearTag on another item's path",
			renderedDoc(`[{image: "a:1", pins: [{tag: x.tag}]}, {image: "b:1", pins: [{digest: b.digest, clearTag: x.tag}]}]`),
			`path "x.tag" overlaps path "x.tag"`},
		{"image with no tag", renderedDoc(`[{image: "example.com/a", pins: [{tag: a.tag}]}]`), "needs the tag the chart renders"},
		{"image with only a digest",
			renderedDoc(`[{image: "example.com/a@sha256:0000000000000000000000000000000000000000000000000000000000000000", pins: [{tag: a.tag}]}]`),
			"is already pinned by digest"},
		{"image with a tag and a digest",
			renderedDoc(`[{image: "example.com/a:1@sha256:0000000000000000000000000000000000000000000000000000000000000000", pins: [{tag: a.tag}]}]`),
			"is already pinned by digest"},
		{"invalid image", renderedDoc(`[{image: "Bad:Ref:1", pins: [{tag: a.tag}]}]`),
			`rendered image "Bad:Ref:1": invalid reference format`},
		{"http blockedBy", renderedDoc(`[{image: "a:1", blockedBy: "http://github.com/example/a/issues/1"}]`),
			`blockedBy is not an https URL`},
		{"blockedBy with no host", renderedDoc(`[{image: "a:1", blockedBy: "https:///issues/1"}]`),
			"is not an https URL"},
		{"blockedBy with only a port", renderedDoc(`[{image: "a:1", blockedBy: "https://:443/issues/1"}]`),
			"is not an https URL"},
		{"blockedBy with whitespace", renderedDoc(`[{image: "a:1", blockedBy: "https://github.com/example/a/issues/1 extra"}]`),
			"is not an https URL"},
		{"blockedBy that is not a URL", renderedDoc(`[{image: "a:1", blockedBy: "example/a#1"}]`),
			"is not an https URL"},
		{"blockedBy that does not parse", renderedDoc(`[{image: "a:1", blockedBy: "https://exa mple.com/%zz"}]`),
			"is not an https URL"},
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

func TestParseDeclaredImagesRenderedBlockedByHidesCredentials(t *testing.T) {
	const want = `[INVALID_REQUEST] declared images of component "c": chart r c@1: rendered image "a:1" ` +
		`blockedBy is not an https URL with a hostname and no credentials`
	tests := []struct {
		name      string
		blockedBy string
		secrets   []string // must not appear in the error
	}{
		{"user and password", "https://user:pass@github.com/example/a/issues/1",
			[]string{"user", "pass"}},
		{"token as the user", "https://ghp_s3cr3tT0ken@github.com/example/a/issues/1",
			[]string{"ghp_s3cr3tT0ken"}},
		{"credentials in a URL that does not parse", "https://user:s3cr3t@exa mple.com/%zz",
			[]string{"user", "s3cr3t"}},
		{"credentials with no scheme", "user:s3cr3t@github.com/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"token with no scheme", "ghp_s3cr3tT0ken@github.com/example/a/issues/1",
			[]string{"ghp_s3cr3tT0ken"}},
		{"credentials after a scheme with no slashes", "https:user:s3cr3t@github.com/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"credentials in the path of a URL with no host", "https:///user:s3cr3t@github.com/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"second URL with credentials after whitespace",
			"https://github.com/example/a/issues/1 https://user:s3cr3t@github.com/example/b/issues/2",
			[]string{"user", "s3cr3t"}},
		{"token in the query of an http URL", "http://github.com/example/a/issues/1?token=s3cr3t",
			[]string{"s3cr3t", "github.com/example"}},
		{"credentials in the path of a URL with a host", "http://github.com/user:s3cr3t@example.com/issues/1",
			[]string{"user", "s3cr3t"}},
		{"scheme-relative URL with a colon in the host", "//user:s3cr3t:443/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"another scheme with a colon in the host", "ftp://user:s3cr3t:21/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"another scheme with a user part", "user://s3cr3t@github.com/example/a/issues/1",
			[]string{"user", "s3cr3t"}},
		{"fragment mark before the user part ends", "http://ghp_s3cr3t#rest@github.com/example/a/issues/1",
			[]string{"ghp_s3cr3t"}},
		{"query mark before the user part ends", "http://ghp_s3cr3t?rest@github.com/example/a/issues/1",
			[]string{"ghp_s3cr3t"}},
		{"numeric password before a fragment mark", "https://:123456#rest@github.com/example/a/issues/1",
			[]string{"123456"}},
		{"encoded at sign in the path", "http://github.com/user:s3cr3t%40example.com/issues/1",
			[]string{"user", "s3cr3t"}},
		{"encoded at sign after a fragment mark", "http://ghp_s3cr3t#rest%40github.com/example/a/issues/1",
			[]string{"ghp_s3cr3t"}},
		{"encoded query in the path", "http://github.com/example/a/issues/1%3Ftoken=s3cr3t",
			[]string{"s3cr3t"}},
		{"token as a path parameter", "http://github.com/example/a/issues/1;token=s3cr3t",
			[]string{"s3cr3t"}},
		{"token as a path segment", "http://hooks.slack.com/services/T00000000/B00000000/s3cr3tT0ken",
			[]string{"s3cr3tT0ken"}},
		{"numeric password as a port with no host", "https://:123456/example/a/issues/1",
			[]string{"123456"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDeclaredImages("c", []byte(renderedDoc(`[{image: "a:1", blockedBy: "`+tt.blockedBy+`"}]`)))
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

func TestParseDeclaredImagesDecodesRendered(t *testing.T) {
	got, err := ParseDeclaredImages("c", []byte(renderedDoc(`[
      {image: "example.com/a:1", pins: [{digest: a.digest, clearTag: a.tag}]},
      {image: "example.com/b:1", blockedBy: "https://example.com/b/1"}]`)))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	digestPath, tagPath, issue := "a.digest", "a.tag", "https://example.com/b/1"
	want := []RenderedImage{
		{Image: "example.com/a:1", Pins: []*ImagePin{{Digest: &digestPath, ClearTag: &tagPath}}},
		{Image: "example.com/b:1", BlockedBy: &issue},
	}
	if !reflect.DeepEqual(got.Charts[0].Rendered, want) {
		t.Errorf("Rendered = %+v, want %+v", got.Charts[0].Rendered, want)
	}
}

func TestPinnableImagePinValues(t *testing.T) {
	dgst := "sha256:" + strings.Repeat("1", 64)
	ptr := func(s string) *string { return &s }
	tests := []struct {
		name string
		item RenderedImage
		want map[string]string
	}{
		{
			name: "reference keeps the repository as written",
			item: RenderedImage{Image: "nginx:1.27", Pins: []*ImagePin{{Reference: ptr("image")}}},
			want: map[string]string{"image": "nginx@" + dgst},
		},
		{
			name: "reference with a registry port",
			item: RenderedImage{Image: "localhost:5000/op/app:v1", Pins: []*ImagePin{{Reference: ptr("app.image")}}},
			want: map[string]string{"app.image": "localhost:5000/op/app@" + dgst},
		},
		{
			name: "digest alone",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{{Digest: ptr("a.digest")}}},
			want: map[string]string{"a.digest": dgst},
		},
		{
			name: "digest with clearTag",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{{Digest: ptr("a.digest"), ClearTag: ptr("a.tag")}}},
			want: map[string]string{"a.digest": dgst, "a.tag": ""},
		},
		{
			name: "sha256Hex",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{{SHA256Hex: ptr("a.sha")}}},
			want: map[string]string{"a.sha": strings.Repeat("1", 64)},
		},
		{
			name: "tag",
			item: RenderedImage{Image: "example.com/a:v1.7.0", Pins: []*ImagePin{{Tag: ptr("a.tag")}}},
			want: map[string]string{"a.tag": "v1.7.0@" + dgst},
		},
		{
			name: "one image at three tag paths",
			item: RenderedImage{Image: "alpine:3.23.3", Pins: []*ImagePin{
				{Tag: ptr("controller.logfile.image.tag")},
				{Tag: ptr("loginsets.slinky.initconf.image.tag")},
				{Tag: ptr("nodesets.slinky.logfile.image.tag")},
			}},
			want: map[string]string{
				"controller.logfile.image.tag":        "3.23.3@" + dgst,
				"loginsets.slinky.initconf.image.tag": "3.23.3@" + dgst,
				"nodesets.slinky.logfile.image.tag":   "3.23.3@" + dgst,
			},
		},
		{
			name: "one image with two forms",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{
				{Reference: ptr("a.image")}, {Digest: ptr("b.image.digest"), ClearTag: ptr("b.image.tag")},
			}},
			want: map[string]string{"a.image": "example.com/a@" + dgst, "b.image.digest": dgst, "b.image.tag": ""},
		},
		{
			name: "item with enabledBy",
			item: RenderedImage{Image: "example.com/a:1", EnabledBy: ptr("a.enabled"), Pins: []*ImagePin{{Tag: ptr("a.tag")}}},
			want: map[string]string{"a.tag": "1@" + dgst},
		},
		{
			name: "blocked",
			item: RenderedImage{Image: "example.com/a:1", BlockedBy: ptr("https://example.com/1")},
		},
		{
			name: "pin with no form",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{{}}},
			want: map[string]string{},
		},
		{
			name: "nil pin beside a pin",
			item: RenderedImage{Image: "example.com/a:1", Pins: []*ImagePin{nil, {Tag: ptr("a.tag")}}},
			want: map[string]string{"a.tag": "1@" + dgst},
		},
		{
			name: "untagged image keeps the whole reference as the repository",
			item: RenderedImage{Image: "example.com/a", Pins: []*ImagePin{{Reference: ptr("image")}}},
			want: map[string]string{"image": "example.com/a@" + dgst},
		},
		{
			name: "untagged image gives a tag pin no tag",
			item: RenderedImage{Image: "example.com/a", Pins: []*ImagePin{{Tag: ptr("a.tag")}}},
			want: map[string]string{"a.tag": "@" + dgst},
		},
		{
			name: "image that does not parse keeps the whole reference as the repository",
			item: RenderedImage{Image: "Bad:Ref:1", Pins: []*ImagePin{{Reference: ptr("image")}}},
			want: map[string]string{"image": "Bad:Ref:1@" + dgst},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.item.PinnableImage().PinValues(dgst)
			if !maps.Equal(got, tt.want) || (got == nil) != (tt.want == nil) {
				t.Errorf("PinValues() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestImagePinForm(t *testing.T) {
	ptr := func(s string) *string { return &s }
	tests := []struct {
		name               string
		pin                *ImagePin
		wantForm, wantPath string
	}{
		{"reference", &ImagePin{Reference: ptr("a.image")}, "reference", "a.image"},
		{"digest with clearTag", &ImagePin{Digest: ptr("a.digest"), ClearTag: ptr("a.tag")}, "digest", "a.digest"},
		{"sha256Hex", &ImagePin{SHA256Hex: ptr("a.sha")}, "sha256Hex", "a.sha"},
		{"tag", &ImagePin{Tag: ptr("a.tag")}, "tag", "a.tag"},
		{"no form", &ImagePin{}, "", ""},
		{"nil", nil, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if form, path := tt.pin.Form(); form != tt.wantForm || path != tt.wantPath {
				t.Errorf("Form() = %q, %q, want %q, %q", form, path, tt.wantForm, tt.wantPath)
			}
		})
	}
}
