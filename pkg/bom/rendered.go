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
	"cmp"
	stderrors "errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"k8s.io/utils/ptr"
)

// RenderedImage is an image a chart renders at the component's values, with
// either its pins or the upstream issue that blocks pinning it. The pins of
// all items of one image together cover every values path that renders it.
//
// EnabledBy, when non-nil, is the dot-separated path of the chart value that
// turns on what renders the image, such as a subchart's enabled flag. Image
// and Pins then describe the chart rendered at the component's values with
// that value on.
type RenderedImage struct {
	Image     string      `yaml:"image"`
	Pins      []*ImagePin `yaml:"pins"`
	BlockedBy *string     `yaml:"blockedBy"`
	EnabledBy *string     `yaml:"enabledBy"`
}

// PinnableImage returns r's image with what it records about pinning it.
func (r RenderedImage) PinnableImage() PinnableImage {
	return PinnableImage(r)
}

// PinnableImage is an image with the pins that set its digest, the upstream
// issue that blocks pinning it, or neither. EnabledBy is as on the
// RenderedImage or DeclaredImage it comes from.
type PinnableImage struct {
	Image     string
	Pins      []*ImagePin
	BlockedBy *string
	EnabledBy *string
}

// ImagePin names one chart value that pins an image by digest, in exactly one
// of four forms. Each path is a dot-separated path of map keys into the
// chart's values. It cannot index a list or escape a dot.
//   - Reference holds the whole reference, pinned as <repository>@<digest>.
//   - Digest holds the digest alone. ClearTag, when set, is set to the empty
//     string.
//   - SHA256Hex holds the hex of a sha256 digest without its sha256: prefix,
//     which the chart adds.
//   - Tag holds the tag, pinned as <tag>@<digest>.
type ImagePin struct {
	Reference *string `yaml:"reference"`
	Digest    *string `yaml:"digest"`
	ClearTag  *string `yaml:"clearTag"`
	SHA256Hex *string `yaml:"sha256Hex"`
	Tag       *string `yaml:"tag"`
}

// PinValues returns the values that pin i.Image to dgst through all of its
// pins, keyed by path. It returns nil when i has no pins, and skips a nil pin
// and a pin that names no form. dgst must be a sha256 digest when a pin has
// the SHA256Hex form.
func (i PinnableImage) PinValues(dgst string) map[string]string {
	if len(i.Pins) == 0 {
		return nil
	}
	repository, tag := splitTag(i.Image)
	values := map[string]string{}
	for _, p := range i.Pins {
		switch {
		case p == nil:
		case p.Reference != nil:
			values[*p.Reference] = repository + "@" + dgst
		case p.Digest != nil:
			values[*p.Digest] = dgst
			if p.ClearTag != nil {
				values[*p.ClearTag] = ""
			}
		case p.SHA256Hex != nil:
			values[*p.SHA256Hex] = strings.TrimPrefix(dgst, "sha256:")
		case p.Tag != nil:
			values[*p.Tag] = tag + "@" + dgst
		}
	}
	return values
}

// Form returns the name of p's form and its path, or empty strings when p is
// nil or names no form.
func (p *ImagePin) Form() (form, path string) {
	switch {
	case p == nil:
	case p.Reference != nil:
		return "reference", *p.Reference
	case p.Digest != nil:
		return "digest", *p.Digest
	case p.SHA256Hex != nil:
		return "sha256Hex", *p.SHA256Hex
	case p.Tag != nil:
		return "tag", *p.Tag
	}
	return "", ""
}

// splitTag returns image as written without its tag, and the tag.
func splitTag(image string) (repository, tag string) {
	n, err := ParseNormalizedImageRef(image)
	if err != nil || n.Tag == "" || n.LatestAdded {
		return image, ""
	}
	return strings.TrimSuffix(image, ":"+n.Tag), n.Tag
}

// checkRendered validates the rendered list of the entry named key and returns
// the paths its pins write.
func (d *DeclaredImages) checkRendered(key string, items []RenderedImage) ([]writtenPath, error) {
	overlap := func(later, earlier writtenPath) error {
		return d.invalid(fmt.Sprintf("%s: rendered image %s: path %q overlaps path %q, "+
			"which this or another item already writes", key, later.describe(), later.path, earlier.path))
	}
	listed := map[itemKey]struct{}{}
	seen := map[string]writtenPath{}
	var written []writtenPath
	for _, i := range items {
		normalized, err := validRenderedRef(i.Image)
		if err != nil {
			return nil, d.invalid(fmt.Sprintf("%s: rendered image %q: %v", key, i.Image, err))
		}
		item := newItemKey(normalized, i.EnabledBy)
		if _, dup := listed[item]; dup {
			return nil, d.invalid(fmt.Sprintf("%s lists rendered image %s twice", key, newItemKey(i.Image, i.EnabledBy).describe()))
		}
		listed[item] = struct{}{}
		itemPaths, err := i.checkPinsOrBlocker()
		if err != nil {
			return nil, d.invalid(fmt.Sprintf("%s: rendered image %q %v", key, i.Image, err))
		}
		for _, w := range itemPaths {
			p := w.path
			if !wellFormedValuePath(p) {
				return nil, d.invalid(fmt.Sprintf("%s: rendered image %q: path %q is not a well-formed dotted path. %s",
					key, i.Image, p, valuePathRule))
			}
			w.label, w.itemKey, w.order = renderedLabel, newItemKey(i.Image, i.EnabledBy), len(written)
			// Reports a repeated path ahead of any problem in a later item.
			if prev, dup := seen[p]; dup && !sharedPin(prev, w) {
				return nil, overlap(w, prev)
			}
			seen[p] = w
			written = append(written, w)
		}
	}
	if later, earlier, found := overlappingPaths(written); found {
		return nil, overlap(later, earlier)
	}
	return written, nil
}

// itemKey identifies an item of one launched or rendered list by its image, in
// the form the list compares images in, and its enabledBy. gate is empty for
// an item with no enabledBy.
type itemKey struct {
	image, gate string
}

func newItemKey(image string, enabledBy *string) itemKey {
	return itemKey{image: image, gate: ptr.Deref(enabledBy, "")}
}

// describe returns k's image, quoted, and its enabledBy if any, for an error.
func (k itemKey) describe() string {
	if k.gate == "" {
		return strconv.Quote(k.image)
	}
	return fmt.Sprintf("%q with enabledBy %q", k.image, k.gate)
}

// Item labels in errors, which also tell a launched item's paths from a
// rendered item's in a writtenPath.
const (
	launchedLabel = "launched image"
	renderedLabel = "rendered image"
)

// writtenPath is a path a pin writes, with the pin, its item's label and key,
// whose image is as written, and the path's position among the paths of its
// entry.
type writtenPath struct {
	path  string
	pin   *ImagePin
	label string
	itemKey
	order int
}

// sharedPin reports whether a and b are one path written by identical pins of
// two items that name the same image the same way, so both write the same
// value for a digest. The items are in different lists or have different
// gates. Pins are identical when they name the same form, path and clearTag.
func sharedPin(a, b writtenPath) bool {
	return a.path == b.path && a.image == b.image && (a.label != b.label || a.gate != b.gate) &&
		reflect.DeepEqual(a.pin, b.pin)
}

// overlappingPaths returns two paths of which one equals the other or lies
// below it, later in entry order first, and reports whether there are any.
// Two paths for which sharedPin reports true do not overlap. It finds every
// overlap only when the paths of each item are together in entry order.
func overlappingPaths(paths []writtenPath) (writtenPath, writtenPath, bool) {
	sorted := slices.Clone(paths)
	slices.SortFunc(sorted, func(a, b writtenPath) int {
		return cmp.Or(compareSegments(a.path, b.path), cmp.Compare(a.order, b.order))
	})
	// Sorted segment by segment, the paths below p come directly after p, so
	// any overlap shows between neighbors. Two copies of a path that differ
	// in image or pin put such a pair between neighbors too, and the copies
	// one item writes are neighbors.
	for k := 1; k < len(sorted); k++ {
		a, b := sorted[k-1], sorted[k]
		if atOrBelow(b.path, a.path) && !sharedPin(a, b) {
			if a.order > b.order {
				return a, b, true
			}
			return b, a, true
		}
	}
	return writtenPath{}, writtenPath{}, false
}

// atOrBelow reports whether dotted path p equals q or lies below it.
func atOrBelow(p, q string) bool {
	return strings.HasPrefix(p, q) && (len(p) == len(q) || p[len(q)] == '.')
}

// compareSegments orders dotted paths segment by segment by ranking the dot
// below every other byte.
func compareSegments(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		switch {
		case a[i] == b[i]:
			continue
		case a[i] == '.':
			return -1
		case b[i] == '.':
			return 1
		}
		return cmp.Compare(a[i], b[i])
	}
	return cmp.Compare(len(a), len(b))
}

// checkPinsOrBlocker returns the paths r's pins write, each with its pin. It
// fails unless r has exactly one of a non-empty pins and a blocker, each pin
// has exactly one form and uses clearTag only with digest, and the blocker is
// an https URL with a hostname and no credentials.
func (r RenderedImage) checkPinsOrBlocker() ([]writtenPath, error) {
	if r.Pins == nil && r.BlockedBy == nil {
		return nil, stderrors.New("needs pins, or a blockedBy URL when no values path can pin it or " +
			"the rendered pin check of make bom-docs cannot verify its pin")
	}
	return pinPaths(r.Pins, r.BlockedBy, "Give a pin for every values path that renders the image, or a blockedBy URL")
}

// pinPaths returns the paths pins write, each with its pin, and none when pins
// and blockedBy are both nil. It fails when both are non-nil, when pins is
// empty but non-nil, when a pin has no form or several or uses clearTag
// without digest, or when blockedBy is not an https URL with a hostname and no
// credentials. The error for an empty pins ends with noPinsHint.
func pinPaths(pins []*ImagePin, blockedBy *string, noPinsHint string) ([]writtenPath, error) {
	switch {
	case pins != nil && blockedBy != nil:
		return nil, stderrors.New("has both pins and blockedBy. Keep one")
	case blockedBy != nil:
		return nil, checkBlockedBy(*blockedBy)
	case pins != nil && len(pins) == 0:
		return nil, stderrors.New("lists no pins. " + noPinsHint)
	}
	var written []writtenPath
	for i, p := range pins {
		paths, err := p.paths()
		if err != nil {
			return nil, stderrors.New("pin " + strconv.Itoa(i+1) + " " + err.Error())
		}
		for _, path := range paths {
			written = append(written, writtenPath{path: path, pin: p})
		}
	}
	return written, nil
}

// paths returns the paths p writes. It fails unless p is non-nil, has exactly
// one form and uses clearTag only with digest.
func (p *ImagePin) paths() ([]string, error) {
	if p == nil {
		return nil, stderrors.New("names no form. Give one of reference, digest, sha256Hex or tag")
	}
	var paths []string
	for _, f := range []*string{p.Reference, p.Digest, p.SHA256Hex, p.Tag} {
		if f != nil {
			paths = append(paths, *f)
		}
	}
	switch {
	case len(paths) == 0:
		return nil, stderrors.New("names no form. Give one of reference, digest, sha256Hex or tag")
	case len(paths) > 1:
		return nil, stderrors.New("names several forms. Give one of reference, digest, sha256Hex or tag")
	case p.ClearTag != nil && p.Digest == nil:
		return nil, stderrors.New("sets clearTag without digest")
	case p.ClearTag != nil:
		paths = append(paths, *p.ClearTag)
	}
	return paths, nil
}

// checkBlockedBy rejects raw unless it is an https URL with a hostname, no
// user part and no whitespace. The error never quotes raw, since any part of
// a rejected URL can hold a credential.
func checkBlockedBy(raw string) error {
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		!strings.ContainsFunc(raw, unicode.IsSpace) {

		return nil
	}
	return stderrors.New("blockedBy is not an https URL with a hostname and no credentials")
}

// validRenderedRef returns ref in its fully qualified form, such as
// docker.io/library/nginx:1.27 for nginx:1.27. It rejects a reference that
// does not parse, has no tag, or is already pinned by digest.
func validRenderedRef(ref string) (string, error) {
	n, err := ParseNormalizedImageRef(ref)
	if err != nil {
		return "", stderrors.Unwrap(err)
	}
	if n.Digest != "" {
		return "", stderrors.New("is already pinned by digest. List only images the chart renders by tag")
	}
	if n.LatestAdded {
		return "", stderrors.New("needs the tag the chart renders")
	}
	return n.Normalized, nil
}

// valuePathRule states the paths wellFormedValuePath accepts.
const valuePathRule = "A path names map keys separated by dots, with no empty segment and no whitespace, " +
	"bracket or backslash, so it cannot index a list or escape a dot"

// wellFormedValuePath reports whether p is a non-empty dotted path of map keys
// with no empty segment and no whitespace. A path that indexes a list, such as
// workers[0].image, or escapes a dot, such as a\.b, is not one, since the
// writer splits on dots only.
func wellFormedValuePath(p string) bool {
	return p != "" && !strings.HasPrefix(p, ".") && !strings.HasSuffix(p, ".") && !strings.Contains(p, "..") &&
		!strings.ContainsAny(p, `[]\`) && !strings.ContainsFunc(p, unicode.IsSpace)
}
