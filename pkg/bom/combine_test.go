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
	"fmt"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// describeCombined returns a line for the launched images of c and one for each
// operator and rendered image, in order. Launched images are named by their
// image.
func describeCombined(c CombinedImages) []string {
	var out []string
	names := func(images []DeclaredImage) string {
		refs := make([]string, 0, len(images))
		for _, i := range images {
			refs = append(refs, i.Image)
		}
		return strings.Join(refs, ",")
	}
	if len(c.Launched) > 0 {
		out = append(out, "launched "+names(c.Launched))
	}
	for _, op := range c.Operators {
		owner := "aicr"
		if op.FromUser {
			owner = "user"
		}
		out = append(out, fmt.Sprintf("%s %s %s block=%s deployed=%s launched=%s", op.State, op.Container, owner, op.Image,
			strings.Join(op.Deployed, ","), names(op.Launched)))
	}
	for _, i := range c.Rendered {
		gate, blocker := "", ""
		if i.EnabledBy != nil {
			gate = *i.EnabledBy
		}
		if i.BlockedBy != nil {
			blocker = *i.BlockedBy
		}
		out = append(out, fmt.Sprintf("rendered %s gate=%s %s", i.Image, gate, blocker))
	}
	return out
}

func TestCombineDeclaredImages(t *testing.T) {
	digestA, digestB := "@sha256:"+testDigest, "@sha256:"+strings.Repeat("0", 64)

	block := func(container, image string, launched ...string) string {
		items := make([]string, 0, len(launched))
		for _, l := range launched {
			items = append(items, fmt.Sprintf("{image: %q, source: s}", l))
		}
		return fmt.Sprintf("{container: %s, image: %q, launched: [%s]}", container, image, strings.Join(items, ", "))
	}
	blocks := func(list ...string) string { return "operators: [" + strings.Join(list, ", ") + "]" }
	item := func(image, gate, blocker string) string {
		if gate != "" {
			gate = ", enabledBy: " + gate
		}
		return fmt.Sprintf("{image: %q, blockedBy: %q%s}", image, "https://example.com/"+blocker, gate)
	}
	rendered := func(list ...string) string { return "rendered: [" + strings.Join(list, ", ") + "]" }
	doc := func(lists string) string { return chartsDoc("c", lists) }
	nextVersion := func(lists string) string {
		return strings.Replace(doc(lists), `sourceVersion: "1"`, `sourceVersion: "2"`, 1)
	}
	// mirrored has an entry with lists from each of two other repositories.
	mirrored := func(lists string) string {
		return "component: c\ncharts:\n" +
			`  - {repository: x, chart: c, sourceVersion: "1", ` + lists + "}\n" +
			`  - {repository: y, chart: c, sourceVersion: "1", ` + lists + "}\n"
	}
	flat := func(image string) string { return fmt.Sprintf("launched: [{image: %q, source: s}]", image) }
	// pod renders a container for each name=image pair.
	pod := func(containers ...string) string {
		var out strings.Builder
		for _, c := range containers {
			name, image, _ := strings.Cut(c, "=")
			fmt.Fprintf(&out, "---\nkind: Pod\nspec:\n  containers:\n    - {name: %s, image: %q}\n", name, image)
		}
		return out.String()
	}
	two := doc(blocks(block("a", "example.com/op-a:1", "a-child:1"), block("b", "example.com/op-b:1", "b-child:1")))
	stock := pod("a=example.com/op-a:1", "b=example.com/op-b:1")
	const stockA = "declared a aicr block=example.com/op-a:1 deployed=example.com/op-a:1 launched=a-child:1"
	const stockB = "declared b aicr block=example.com/op-b:1 deployed=example.com/op-b:1 launched=b-child:1"

	tests := []struct {
		name       string
		base, user string // images.yaml documents, empty for no file
		render     string // empty for no render
		want       []string
		wantErr    string // substring, empty when valid
	}{
		{name: "no file", render: stock},
		{name: "AICR's blocks alone", base: two, render: stock, want: []string{stockA, stockB}},
		{name: "AICR's flat list alone", base: doc(flat("child:1")), render: stock, want: []string{"launched child:1"}},

		{name: "user's block for AICR's build wins, at another registry", base: two,
			user: doc(blocks(block("a", "mirror.example.com/x/op-a:1", "mine:1"))), render: stock,
			want: []string{"declared a user block=mirror.example.com/x/op-a:1 deployed=example.com/op-a:1 launched=mine:1", stockB}},
		{name: "user's block for the user's build", base: two, user: doc(blocks(block("a", "example.com/op-a:2"))),
			render: pod("a=example.com/op-a:2", "b=example.com/op-b:1"),
			want:   []string{"declared a user block=example.com/op-a:2 deployed=example.com/op-a:2 launched=", stockB}},
		{name: "user's block for a build that is not deployed", base: two,
			user: doc(blocks(block("a", "example.com/op-a:2", "mine:1"))), render: stock, want: []string{stockA, stockB}},
		{name: "another build with no block", base: two, render: pod("a=example.com/op-a:2", "b=example.com/op-b:1"),
			want: []string{"other-build a aicr block=example.com/op-a:1 deployed=example.com/op-a:2 launched=a-child:1", stockB}},
		{name: "another build with a user's block for a third one", base: two,
			user:   doc(blocks(block("a", "example.com/op-a:3", "mine:1"))),
			render: pod("a=example.com/op-a:2", "b=example.com/op-b:1"),
			want:   []string{"other-build a aicr block=example.com/op-a:1 deployed=example.com/op-a:2 launched=a-child:1", stockB}},
		{name: "another build of an operator only the user names", user: doc(blocks(block("a", "op-a:1", "mine:1"))),
			render: pod("a=op-a:2"), want: []string{"other-build a user block=op-a:1 deployed=op-a:2 launched=mine:1"}},

		{name: "container not in the render", base: two, render: pod("b=example.com/op-b:1"),
			want: []string{"not-rendered a aicr block=example.com/op-a:1 deployed= launched=a-child:1", stockB}},
		{name: "no render keeps every block but AICR's for a build the user names", base: two,
			user: doc(blocks(block("a", "op-a:1", "mine:1"), block("b", "op-b:2"))),
			want: []string{"not-rendered a user block=op-a:1 deployed= launched=mine:1",
				"not-rendered b aicr block=example.com/op-b:1 deployed= launched=b-child:1",
				"not-rendered b user block=op-b:2 deployed= launched="}},

		{name: "unrelated container with the operator's container name",
			base: doc(blocks(block("a", "op-a:1", "a-child:1"))), render: pod("a=op-a:1", "a=unrelated:1"),
			want: []string{"declared a aicr block=op-a:1 deployed=op-a:1 launched=a-child:1"}},
		{name: "unrelated container beside a user's block for AICR's build",
			base: doc(blocks(block("a", "op-a:1", "a-child:1"))), user: doc(blocks(block("a", "op-a:1", "mine:1"))),
			render: pod("a=op-a:1", "a=unrelated:1"),
			want:   []string{"declared a user block=op-a:1 deployed=op-a:1 launched=mine:1"}},
		{name: "unrelated container beside a user's block for the user's build",
			base: doc(blocks(block("a", "op-a:1", "a-child:1"))), user: doc(blocks(block("a", "op-a:2", "mine:1"))),
			render: pod("a=op-a:2", "a=unrelated:1"),
			want: []string{"other-build a aicr block=op-a:1 deployed=unrelated:1 launched=a-child:1",
				"declared a user block=op-a:2 deployed=op-a:2 launched=mine:1"}},
		{name: "one of two operators that share a container name is another build",
			base:   doc(blocks(block("a", "op-a:1", "a-child:1"), block("a", "op-b:1", "b-child:1"))),
			render: pod("a=op-a:2", "a=op-b:1"),
			want: []string{"other-build a aicr block=op-a:1 deployed=op-a:2 launched=a-child:1",
				"declared a aicr block=op-b:1 deployed=op-b:1 launched=b-child:1"}},
		{name: "blocks that differ by digest both apply to a tag",
			base:   doc(blocks(block("a", "op-a:1"+digestA, "a-child:1"), block("a", "op-a:1"+digestB, "b-child:1"))),
			render: pod("a=op-a:1"),
			want: []string{"declared a aicr block=op-a:1" + digestA + " deployed=op-a:1 launched=a-child:1",
				"declared a aicr block=op-a:1" + digestB + " deployed=op-a:1 launched=b-child:1"}},
		{name: "user's block for a tag replaces AICR's blocks that differ by digest",
			base:   doc(blocks(block("a", "op-a:1"+digestA, "a-child:1"), block("a", "op-a:1"+digestB, "b-child:1"))),
			user:   doc(blocks(block("a", "op-a:1"+digestA, "mine:1"))),
			render: pod("a=op-a:1"),
			want:   []string{"declared a user block=op-a:1" + digestA + " deployed=op-a:1 launched=mine:1"}},
		{name: "deployed image that is not a reference",
			base:   doc(blocks(block("a", "op-a:1")) + ", " + rendered(item("r:1", "", "aicr"))),
			render: pod("a=Not Valid"), want: []string{"rendered r:1 gate= https://example.com/aicr"},
			wantErr: `component "c": operator container "a" runs image "Not Valid"`},

		{name: "flat user file replaces AICR's launched images", base: two, user: doc(flat("mine:1")), render: stock,
			want: []string{"launched mine:1"}},
		{name: "empty flat list replaces AICR's launched images", base: two,
			user: doc("launched: [], " + rendered(item("r:1", "", "user"))), render: stock,
			want: []string{"rendered r:1 gate= https://example.com/user"}},
		{name: "flat user file with no entry for the version",
			base: doc(blocks(block("a", "op-a:1")) + ", " + rendered(item("r:1", "", "aicr"))), user: nextVersion(flat("mine:1")),
			render: pod("a=op-a:1"), want: []string{"rendered r:1 gate= https://example.com/aicr"}, wantErr: "no entry for chart r c@1"},
		{name: "user's blocks beside AICR's flat list", base: doc(flat("child:1")),
			user: doc(blocks(block("a", "op-a:1", "mine:1"))), render: pod("a=op-a:1"),
			want: []string{"launched child:1", "declared a user block=op-a:1 deployed=op-a:1 launched=mine:1"}},

		{name: "user's blocks for another version", base: two, user: nextVersion(blocks(block("a", "example.com/op-a:1"))),
			render: stock, want: []string{stockA, stockB}},
		{name: "user's blocks for another version with no AICR file", user: nextVersion(blocks(block("a", "op-a:1"))),
			render: stock, wantErr: "no entry for chart r c@1"},
		{name: "AICR's blocks for another version", base: nextVersion(blocks(block("a", "op-a:1"))), render: stock,
			wantErr: "no entry for chart r c@1"},
		{name: "user's blocks for a version AICR has no entry for",
			base: nextVersion(blocks(block("a", "op-a:1", "a-child:1"), block("b", "op-b:1", "b-child:1"), block("gone", "op-c:1"))),
			user: doc(blocks(block("a", "op-a:2", "mine:1"))), render: pod("a=op-a:2", "b=op-b:1"),
			want: []string{"declared a user block=op-a:2 deployed=op-a:2 launched=mine:1",
				"other-build b aicr block= deployed=op-b:1 launched="}},
		{name: "image that is not a reference in a container only AICR's entry for another version names",
			base:   nextVersion(blocks(block("b", "op-b:1", "b-child:1"))),
			user:   doc(blocks(block("a", "op-a:1", "mine:1")) + ", " + rendered(item("r:1", "", "user"))),
			render: pod("a=op-a:1", "b=Not Valid"), want: []string{"rendered r:1 gate= https://example.com/user"},
			wantErr: `declared images of component "c": operator container "b" runs image "Not Valid"`},
		{name: "user's blocks for a chart AICR has no entry for",
			base: strings.Replace(two, "chart: c,", "chart: other,", 1), user: doc(blocks(block("a", "op-a:1", "mine:1"))),
			render: stock, want: []string{"declared a user block=op-a:1 deployed=example.com/op-a:1 launched=mine:1"}},
		{name: "user's rendered list for a version AICR has no entry for", base: nextVersion(blocks(block("a", "op-a:1"))),
			user: doc(rendered(item("r:1", "", "user"))), render: stock,
			want: []string{"rendered r:1 gate= https://example.com/user"}, wantErr: "no entry for chart r c@1"},
		{name: "user's blocks for a version AICR has no entry for, with no render",
			base: nextVersion(blocks(block("a", "op-a:1", "a-child:1"), block("b", "op-b:1", "b-child:1"))),
			user: doc(blocks(block("a", "op-a:2", "mine:1"))),
			want: []string{"not-rendered a user block=op-a:2 deployed= launched=mine:1"}},
		{name: "user's blocks for a version AICR's flat list has no entry for", base: nextVersion(flat("child:1")),
			user: doc(blocks(block("a", "op-a:1", "mine:1"))), render: stock,
			want:    []string{"declared a user block=op-a:1 deployed=example.com/op-a:1 launched=mine:1"},
			wantErr: "only a user's launched list replaces it: [INVALID_REQUEST] declared images of component \"c\": no entry"},
		{name: "user's blocks beside several AICR entries that match",
			base: mirrored(blocks(block("a", "op-a:1", "a-child:1"), block("b", "op-b:1", "b-child:1")) + ", " +
				rendered(item("r:1", "", "aicr"))),
			user: doc(blocks(block("a", "op-a:1", "mine:1"))), render: pod("a=op-a:1", "b=op-b:1"),
			want: []string{"declared a user block=op-a:1 deployed=op-a:1 launched=mine:1",
				"other-build b aicr block= deployed=op-b:1 launched="}},
		{name: "several user entries that match", base: two, user: mirrored(blocks(block("a", "op-a:1"))),
			render: stock, wantErr: "matches 2 entries from other repositories"},
		{name: "user file with no charts entries", base: two, user: launchedManifestDoc(`[{image: "mine:1", source: s}]`),
			render: stock, wantErr: "manifests entries do not apply"},

		{name: "rendered lists combine by image and gate",
			base: doc(blocks(block("a", "op-a:1", "a-child:1")) + ", " + rendered(item("r:1", "", "aicr"), item("r:1", "x.on", "aicr"),
				item("r:1", "y.on", "aicr"), item("s:1", "", "aicr"))),
			user:   doc(rendered(item("docker.io/library/r:1", "x.on", "user"), item("t:1", "", "user"))),
			render: pod("a=op-a:1"),
			want: []string{"declared a aicr block=op-a:1 deployed=op-a:1 launched=a-child:1",
				"rendered r:1 gate= https://example.com/aicr", "rendered r:1 gate=y.on https://example.com/aicr",
				"rendered s:1 gate= https://example.com/aicr", "rendered docker.io/library/r:1 gate=x.on https://example.com/user",
				"rendered t:1 gate= https://example.com/user"}},
	}
	parse := func(t *testing.T, data string) *DeclaredImages {
		t.Helper()
		if data == "" {
			return nil
		}
		d, err := ParseDeclaredImages("c", []byte(data))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rc *RenderedContainers
			if tt.render != "" {
				var err error
				if rc, err = IndexRenderedContainers([]byte(tt.render)); err != nil {
					t.Fatalf("IndexRenderedContainers() error = %v", err)
				}
			}
			got, err := CombineDeclaredImages(parse(t, tt.base), parse(t, tt.user),
				DeployedComponent{Type: TypeHelm, Repository: "r", Chart: "c", Version: "1"}, rc)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			} else if err != nil {
				t.Fatalf("CombineDeclaredImages() error = %v", err)
			}
			if lines := describeCombined(got); !slices.Equal(lines, tt.want) {
				t.Errorf("CombineDeclaredImages() =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestCombineDeclaredImagesManifests(t *testing.T) {
	manifests := func(launched string) *DeclaredImages {
		d, err := ParseDeclaredImages("c", []byte(launchedManifestDoc(`[{image: "`+launched+`", source: s}]`)))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	tests := []struct {
		name       string
		base, user *DeclaredImages
		image      string
		want       []string
		wantErr    string // substring, empty when valid
	}{
		{"no file", nil, nil, "op:1", nil, ""},
		{"AICR's file alone", manifests("child:1"), nil, "op:1", []string{"launched child:1"}, ""},
		{"user's file replaces AICR's", manifests("child:1"), manifests("mine:1"), "op:1", []string{"launched mine:1"}, ""},
		{"operator with no entry", manifests("child:1"), nil, "op:2", nil, "no entry for operator image op:2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CombineDeclaredImages(tt.base, tt.user,
				DeployedComponent{Type: TypeManifest, ManifestImages: []string{tt.image}}, nil)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			} else if err != nil {
				t.Fatalf("CombineDeclaredImages() error = %v", err)
			}
			if lines := describeCombined(got); !slices.Equal(lines, tt.want) {
				t.Errorf("CombineDeclaredImages() = %q, want %q", lines, tt.want)
			}
		})
	}
}
