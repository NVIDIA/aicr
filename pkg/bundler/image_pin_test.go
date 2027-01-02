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

package bundler

import (
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/valuepath"
)

const (
	pinTestImage  = "registry.example.com/example/operator:v1.2.0"
	pinTestRepo   = "registry.example.com/example/operator"
	pinTestDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pinTestOther  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// pinTestSecret stands in for a credential held in chart values.
	pinTestSecret = "s3cr3t-token"
)

func pinPath(p string) *string { return &p }

func pinItem(pins ...*bom.ImagePin) bom.PinnableImage {
	return bom.PinnableImage{Image: pinTestImage, Pins: pins}
}

func TestPinImageWrites(t *testing.T) {
	tests := []struct {
		name   string
		item   bom.PinnableImage
		values map[string]any
		want   map[string]any
	}{
		{
			name:   "reference into empty values",
			item:   pinItem(&bom.ImagePin{Reference: pinPath("operator.image")}),
			values: map[string]any{},
			want:   map[string]any{"operator": map[string]any{"image": pinTestRepo + "@" + pinTestDigest}},
		},
		{
			name: "reference replaces the tagged reference",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image")}),
			values: map[string]any{"operator": map[string]any{
				"image": pinTestImage, "pullPolicy": "IfNotPresent",
			}},
			want: map[string]any{"operator": map[string]any{
				"image": pinTestRepo + "@" + pinTestDigest, "pullPolicy": "IfNotPresent",
			}},
		},
		{
			name:   "digest into empty values",
			item:   pinItem(&bom.ImagePin{Digest: pinPath("webhook.image.digest")}),
			values: map[string]any{},
			want:   map[string]any{"webhook": map[string]any{"image": map[string]any{"digest": pinTestDigest}}},
		},
		{
			name: "digest replaces an empty digest and keeps the tag",
			item: pinItem(&bom.ImagePin{Digest: pinPath("webhook.image.digest")}),
			values: map[string]any{"webhook": map[string]any{"image": map[string]any{
				"digest": "", "tag": "v1.2.0",
			}}},
			want: map[string]any{"webhook": map[string]any{"image": map[string]any{
				"digest": pinTestDigest, "tag": "v1.2.0",
			}}},
		},
		{
			name:   "digest with clearTag into empty values",
			item:   pinItem(&bom.ImagePin{Digest: pinPath("webhook.image.digest"), ClearTag: pinPath("webhook.image.tag")}),
			values: map[string]any{},
			want: map[string]any{"webhook": map[string]any{"image": map[string]any{
				"digest": pinTestDigest, "tag": "",
			}}},
		},
		{
			name: "digest with clearTag clears the tag",
			item: pinItem(&bom.ImagePin{Digest: pinPath("webhook.image.digest"), ClearTag: pinPath("webhook.image.tag")}),
			values: map[string]any{"webhook": map[string]any{"image": map[string]any{
				"repository": pinTestRepo, "tag": "v1.2.0",
			}}},
			want: map[string]any{"webhook": map[string]any{"image": map[string]any{
				"repository": pinTestRepo, "digest": pinTestDigest, "tag": "",
			}}},
		},
		{
			name: "sha256Hex replaces an empty value and keeps the tag",
			item: pinItem(&bom.ImagePin{SHA256Hex: pinPath("server.image.sha")}),
			values: map[string]any{"server": map[string]any{"image": map[string]any{
				"sha": "", "tag": "v1.2.0",
			}}},
			want: map[string]any{"server": map[string]any{"image": map[string]any{
				"sha": strings.Repeat("a", 64), "tag": "v1.2.0",
			}}},
		},
		{
			name:   "tag into empty values",
			item:   pinItem(&bom.ImagePin{Tag: pinPath("sidecar.image.tag")}),
			values: map[string]any{},
			want:   map[string]any{"sidecar": map[string]any{"image": map[string]any{"tag": "v1.2.0@" + pinTestDigest}}},
		},
		{
			name:   "tag replaces the tag",
			item:   pinItem(&bom.ImagePin{Tag: pinPath("sidecar.image.tag")}),
			values: map[string]any{"sidecar": map[string]any{"image": map[string]any{"tag": "v1.2.0"}}},
			want:   map[string]any{"sidecar": map[string]any{"image": map[string]any{"tag": "v1.2.0@" + pinTestDigest}}},
		},
		{
			name: "a tag that looks like a number is written as a string over a number",
			item: bom.PinnableImage{
				Image: "registry.example.com/example/app:1.10",
				Pins:  []*bom.ImagePin{{Tag: pinPath("app.tag")}, {Digest: pinPath("hook.digest"), ClearTag: pinPath("hook.tag")}},
			},
			values: map[string]any{"app": map[string]any{"tag": 1.1}, "hook": map[string]any{"tag": 1}},
			want: map[string]any{
				"app":  map[string]any{"tag": "1.10@" + pinTestDigest},
				"hook": map[string]any{"digest": pinTestDigest, "tag": ""},
			},
		},
		{
			name: "null and a bool are replaced",
			item: pinItem(&bom.ImagePin{Tag: pinPath("a.tag")}, &bom.ImagePin{Reference: pinPath("b.image")}),
			values: map[string]any{
				"a": map[string]any{"tag": nil},
				"b": map[string]any{"image": true},
			},
			want: map[string]any{
				"a": map[string]any{"tag": "v1.2.0@" + pinTestDigest},
				"b": map[string]any{"image": pinTestRepo + "@" + pinTestDigest},
			},
		},
		{
			name: "several pins are all written",
			item: pinItem(
				&bom.ImagePin{Tag: pinPath("controller.sidecar.image.tag")},
				&bom.ImagePin{Tag: pinPath("worker.sidecar.image.tag")},
				&bom.ImagePin{Reference: pinPath("init.image")},
			),
			values: map[string]any{"worker": map[string]any{"replicas": 2}},
			want: map[string]any{
				"controller": map[string]any{"sidecar": map[string]any{"image": map[string]any{"tag": "v1.2.0@" + pinTestDigest}}},
				"worker": map[string]any{
					"replicas": 2,
					"sidecar":  map[string]any{"image": map[string]any{"tag": "v1.2.0@" + pinTestDigest}},
				},
				"init": map[string]any{"image": pinTestRepo + "@" + pinTestDigest},
			},
		},
		{
			name:   "a deep path creates its intermediate maps",
			item:   pinItem(&bom.ImagePin{Reference: pinPath("a.b.c.d.image")}),
			values: map[string]any{"a": map[string]any{"x": 1}},
			want: map[string]any{"a": map[string]any{
				"x": 1,
				"b": map[string]any{"c": map[string]any{"d": map[string]any{"image": pinTestRepo + "@" + pinTestDigest}}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := pinImage(tt.values, tt.item, pinTestDigest); err != nil {
				t.Fatalf("pinImage() error = %v", err)
			}
			if !reflect.DeepEqual(tt.values, tt.want) {
				t.Errorf("values = %#v, want %#v", tt.values, tt.want)
			}
			for path, want := range tt.item.PinValues(pinTestDigest) {
				got, _ := valuepath.Get(tt.values, path)
				if s, ok := got.(string); !ok || s != want {
					t.Errorf("value at %q = %#v, want the string %q", path, got, want)
				}
			}
		})
	}
}

func TestPinImageRefuses(t *testing.T) {
	valid := pinItem(&bom.ImagePin{Reference: pinPath("operator.image")})
	// Two keys holding one map, as no YAML decode produces but Go code can.
	shared := map[string]any{"value": "v1"}
	sharedEmpty := map[string]any{}
	tests := []struct {
		name      string
		nilValues bool
		values    map[string]any
		before    map[string]any
		item      bom.PinnableImage
		dgst      string
		want      string
	}{
		{
			name:      "nil values",
			nilValues: true,
			item:      valid,
			dgst:      pinTestDigest,
			want:      "the values are nil",
		},
		{
			name: "digest too short",
			item: valid,
			dgst: "sha256:abc",
			want: "is not a digest AICR accepts",
		},
		{
			name: "sha512 digest through a sha256Hex pin",
			item: pinItem(&bom.ImagePin{SHA256Hex: pinPath("operator.sha")}),
			dgst: "sha512:" + strings.Repeat("a", 128),
			want: `path "operator.sha" takes the hex of a sha256 digest`,
		},
		{
			name: "blocked item",
			item: bom.PinnableImage{Image: pinTestImage, BlockedBy: pinPath("https://example.com/issues/1")},
			dgst: pinTestDigest,
			want: "blocked upstream",
		},
		{
			name: "blocked item that also has pins",
			item: bom.PinnableImage{
				Image:     pinTestImage,
				Pins:      []*bom.ImagePin{{Reference: pinPath("operator.image")}},
				BlockedBy: pinPath("https://example.com/issues/1"),
			},
			dgst: pinTestDigest,
			want: "blocked upstream",
		},
		{
			name: "nil pins",
			item: bom.PinnableImage{Image: pinTestImage},
			dgst: pinTestDigest,
			want: "lists no pins",
		},
		{
			name: "empty pins",
			item: bom.PinnableImage{Image: pinTestImage, Pins: []*bom.ImagePin{}},
			dgst: pinTestDigest,
			want: "lists no pins",
		},
		{
			name: "nil pin",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image")}, nil),
			dgst: pinTestDigest,
			want: "pin 2 names no form",
		},
		{
			name: "pin with clearTag alone",
			item: pinItem(&bom.ImagePin{ClearTag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "pin 1 names no form",
		},
		{
			name: "digest and clearTag name the same path",
			item: pinItem(&bom.ImagePin{Digest: pinPath("operator.tag"), ClearTag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "name a path twice",
		},
		{
			name: "two pins name the same path",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image")}, &bom.ImagePin{Tag: pinPath("operator.image")}),
			dgst: pinTestDigest,
			want: "name a path twice",
		},
		{
			name: "clearTag of one pin names the digest path of another",
			item: pinItem(
				&bom.ImagePin{Digest: pinPath("operator.digest")},
				&bom.ImagePin{Digest: pinPath("webhook.digest"), ClearTag: pinPath("operator.digest")},
			),
			dgst: pinTestDigest,
			want: "name a path twice",
		},
		{
			name: "pin with two forms",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image"), Tag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "pin with reference and digest",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image"), Digest: pinPath("operator.digest")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "pin with digest and tag",
			item: pinItem(&bom.ImagePin{Digest: pinPath("operator.digest"), Tag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "pin with digest, tag and clearTag",
			item: pinItem(&bom.ImagePin{
				Digest: pinPath("operator.digest"), Tag: pinPath("operator.version"), ClearTag: pinPath("operator.tag"),
			}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "clearTag beside a reference",
			item: pinItem(&bom.ImagePin{Reference: pinPath("operator.image"), ClearTag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "clearTag beside a tag",
			item: pinItem(&bom.ImagePin{Tag: pinPath("operator.version"), ClearTag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name: "clearTag beside a sha256Hex",
			item: pinItem(&bom.ImagePin{SHA256Hex: pinPath("operator.sha"), ClearTag: pinPath("operator.tag")}),
			dgst: pinTestDigest,
			want: "a path their form does not write",
		},
		{
			name:   "ancestor is a string",
			values: map[string]any{"operator": pinTestSecret},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path segment "operator" exists but is not a map`,
		},
		{
			name:   "deeper ancestor is a string",
			values: map[string]any{"a": map[string]any{"b": pinTestSecret}},
			item:   pinItem(&bom.ImagePin{Tag: pinPath("a.b.c.tag")}),
			dgst:   pinTestDigest,
			want:   "a.b.c.tag",
		},
		{
			name:   "ancestor is null",
			values: map[string]any{"operator": nil},
			item:   valid,
			dgst:   pinTestDigest,
			want:   "operator.image",
		},
		{
			name:   "ancestor is a list",
			values: map[string]any{"operator": []any{pinTestSecret}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   "operator.image",
		},
		{
			name:   "ancestor is a typed map",
			values: map[string]any{"operator": map[string]string{"token": pinTestSecret}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path segment "operator" exists but is not a map`,
		},
		{
			name:   "ancestor is a nil map",
			values: map[string]any{"operator": map[string]any(nil)},
			before: map[string]any{"operator": map[string]any(nil)},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" runs through a nil map at "operator"`,
		},
		{
			name:   "deeper ancestor is a nil map",
			values: map[string]any{"a": map[string]any{"b": map[string]any(nil)}},
			before: map[string]any{"a": map[string]any{"b": map[string]any(nil)}},
			item:   pinItem(&bom.ImagePin{Tag: pinPath("a.b.c.tag")}),
			dgst:   pinTestDigest,
			want:   `path "a.b.c.tag" runs through a nil map at "a.b"`,
		},
		{
			name:   "path holds a nil map",
			values: map[string]any{"operator": map[string]any{"image": map[string]any(nil)}},
			before: map[string]any{"operator": map[string]any{"image": map[string]any(nil)}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" holds a map or a list`,
		},
		{
			name:   "path holds a map",
			values: map[string]any{"operator": map[string]any{"image": map[string]any{"pullSecret": pinTestSecret}}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" holds a map or a list`,
		},
		{
			name:   "path holds a list",
			values: map[string]any{"operator": map[string]any{"image": []any{pinTestSecret}}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" holds a map or a list`,
		},
		{
			name:   "path holds a typed list",
			values: map[string]any{"operator": map[string]any{"image": []string{pinTestSecret}}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" holds a map or a list`,
		},
		{
			name:   "path holds an array",
			values: map[string]any{"operator": map[string]any{"image": [1]string{pinTestSecret}}},
			item:   valid,
			dgst:   pinTestDigest,
			want:   `path "operator.image" holds a map or a list`,
		},
		{
			name:   "a clearTag through a shared map would erase the digest",
			values: map[string]any{"x": shared, "y": shared},
			item:   pinItem(&bom.ImagePin{Digest: pinPath("x.value"), ClearTag: pinPath("y.value")}),
			dgst:   pinTestDigest,
			want:   `"x" and "y" are the same map`,
		},
		{
			name:   "a write through a shared map would break a later path",
			values: map[string]any{"x": sharedEmpty, "y": sharedEmpty},
			item:   pinItem(&bom.ImagePin{Reference: pinPath("x.image")}, &bom.ImagePin{Tag: pinPath("y.image.tag")}),
			dgst:   pinTestDigest,
			want:   `"x" and "y" are the same map`,
		},
		{
			name:   "second pin fails and the first stays unwritten",
			values: map[string]any{"z": pinTestSecret},
			item:   pinItem(&bom.ImagePin{Reference: pinPath("a.image")}, &bom.ImagePin{Tag: pinPath("z.tag")}),
			dgst:   pinTestDigest,
			want:   "z.tag",
		},
		{
			name:   "second pin holds a map and the first stays unwritten",
			values: map[string]any{"z": map[string]any{"tag": map[string]any{"token": pinTestSecret}}},
			item:   pinItem(&bom.ImagePin{Reference: pinPath("a.image")}, &bom.ImagePin{Tag: pinPath("z.tag")}),
			dgst:   pinTestDigest,
			want:   `path "z.tag" holds a map or a list`,
		},
		{
			name:   "second pin runs through a nil map and the first stays unwritten",
			values: map[string]any{"z": map[string]any(nil)},
			before: map[string]any{"z": map[string]any(nil)},
			item:   pinItem(&bom.ImagePin{Reference: pinPath("a.image")}, &bom.ImagePin{Tag: pinPath("z.c.tag")}),
			dgst:   pinTestDigest,
			want:   `path "z.c.tag" runs through a nil map at "z"`,
		},
		{
			name:   "a path below another path of the item",
			values: map[string]any{},
			item:   pinItem(&bom.ImagePin{Reference: pinPath("x.image")}, &bom.ImagePin{Tag: pinPath("x.image.tag")}),
			dgst:   pinTestDigest,
			want:   "x.image.tag",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := tt.values
			if values == nil && !tt.nilValues {
				values = map[string]any{"operator": map[string]any{"token": pinTestSecret}}
			}
			// The copy turns a nil map into an empty one, so a case holding a nil
			// map gives its own before.
			before := tt.before
			if before == nil && values != nil {
				before = component.DeepCopyMap(values)
			}
			err := pinImage(values, tt.item, tt.dgst)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
			if err == nil {
				return
			}
			if !strings.Contains(err.Error(), tt.item.Image) {
				t.Errorf("error = %q, want it to name image %q", err, tt.item.Image)
			}
			if strings.Contains(err.Error(), pinTestSecret) {
				t.Errorf("error = %q quotes a value from the values", err)
			}
			if !reflect.DeepEqual(values, before) {
				t.Errorf("values = %#v after a refusal, want them unchanged %#v", values, before)
			}
		})
	}
}

// TestPinImageNamesFirstSortedPath repeats the call because a single
// call misses an unsorted loop about one time in eight, when map iteration
// over the two keys happens to start at the sorted-first key.
func TestPinImageNamesFirstSortedPath(t *testing.T) {
	item := pinItem(&bom.ImagePin{Tag: pinPath("z.tag")}, &bom.ImagePin{Reference: pinPath("a.image")})
	for range 64 {
		values := map[string]any{
			"a": map[string]any{"image": map[string]any{"token": pinTestSecret}},
			"z": map[string]any{"tag": map[string]any{"token": pinTestSecret}},
		}
		err := pinImage(values, item, pinTestDigest)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `path "a.image" holds a map or a list`)
		if t.Failed() {
			return
		}
	}
}

// TestPinImageRefusesValuesHoldingThemselves stands apart from the
// refusal table, whose DeepCopyMap of the values would recurse forever here.
func TestPinImageRefusesValuesHoldingThemselves(t *testing.T) {
	values := map[string]any{}
	values["x"] = values
	err := pinImage(values, pinItem(&bom.ImagePin{Reference: pinPath("x.image")}), pinTestDigest)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `the values root and "x" are the same map`)
	if len(values) != 1 {
		t.Errorf("values has %d keys after a refusal, want only x", len(values))
	}
}

func TestPinImageRepeats(t *testing.T) {
	item := pinItem(
		&bom.ImagePin{Reference: pinPath("operator.image")},
		&bom.ImagePin{Digest: pinPath("webhook.digest"), ClearTag: pinPath("webhook.tag")},
		&bom.ImagePin{Tag: pinPath("sidecar.tag")},
	)
	pinned := func(dgst string) map[string]any {
		return map[string]any{
			"operator": map[string]any{"image": pinTestRepo + "@" + dgst},
			"webhook":  map[string]any{"digest": dgst, "tag": ""},
			"sidecar":  map[string]any{"tag": "v1.2.0@" + dgst},
		}
	}
	tests := []struct {
		name   string
		second string
	}{
		{"same digest twice", pinTestDigest},
		{"another digest replaces the first", pinTestOther},
		{"a sha512 digest replaces the first", "sha512:" + strings.Repeat("a", 128)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := map[string]any{"webhook": map[string]any{"tag": "v1.2.0"}}
			if err := pinImage(values, item, pinTestDigest); err != nil {
				t.Fatalf("first pinImage() error = %v", err)
			}
			if err := pinImage(values, item, tt.second); err != nil {
				t.Fatalf("second pinImage() error = %v", err)
			}
			if want := pinned(tt.second); !reflect.DeepEqual(values, want) {
				t.Errorf("values = %#v, want %#v", values, want)
			}
		})
	}
}
