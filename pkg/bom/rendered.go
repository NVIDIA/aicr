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
	stderrors "errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/distribution/reference"
)

// RenderedImage is an image a chart renders at the component's values, with
// either the values path that pins it by digest or the upstream issue that
// blocks pinning it.
type RenderedImage struct {
	Image     string    `yaml:"image"`
	Pin       *ImagePin `yaml:"pin"`
	BlockedBy *string   `yaml:"blockedBy"`
}

// ImagePin names the chart value that pins an image by digest, in exactly one
// of three forms. Each path is a dot-separated path into the chart's values.
//   - Reference holds the whole reference, pinned as <repository>@<digest>.
//   - Digest holds the digest alone. ClearTag, when set, is set to the empty
//     string.
//   - Tag holds the tag, pinned as <tag>@<digest>.
type ImagePin struct {
	Reference *string `yaml:"reference"`
	Digest    *string `yaml:"digest"`
	ClearTag  *string `yaml:"clearTag"`
	Tag       *string `yaml:"tag"`
}

// PinValues returns the values that pin r.Image to dgst, keyed by path. It
// returns nil when r has no pin or its pin names no form.
func (r RenderedImage) PinValues(dgst string) map[string]string {
	p := r.Pin
	if p == nil {
		return nil
	}
	repository, tag := splitTag(r.Image)
	switch {
	case p.Reference != nil:
		return map[string]string{*p.Reference: repository + "@" + dgst}
	case p.Digest != nil:
		values := map[string]string{*p.Digest: dgst}
		if p.ClearTag != nil {
			values[*p.ClearTag] = ""
		}
		return values
	case p.Tag != nil:
		return map[string]string{*p.Tag: tag + "@" + dgst}
	}
	return nil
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
	case p.Tag != nil:
		return "tag", *p.Tag
	}
	return "", ""
}

// splitTag returns image as written without its tag, and the tag.
func splitTag(image string) (repository, tag string) {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return image, ""
	}
	tagged, ok := named.(reference.Tagged)
	if !ok {
		return image, ""
	}
	return strings.TrimSuffix(image, ":"+tagged.Tag()), tagged.Tag()
}

// checkRendered validates the rendered list of the entry named key.
func (d *DeclaredImages) checkRendered(key string, items []RenderedImage) error {
	images := map[string]struct{}{}
	var paths []string
	for _, i := range items {
		normalized, err := validRenderedRef(i.Image)
		if err != nil {
			return d.invalid(fmt.Sprintf("%s: rendered image %q: %v", key, i.Image, err))
		}
		if _, dup := images[normalized]; dup {
			return d.invalid(fmt.Sprintf("%s lists rendered image %q twice", key, i.Image))
		}
		images[normalized] = struct{}{}
		itemPaths, err := i.checkPinOrBlocker()
		if err != nil {
			return d.invalid(fmt.Sprintf("%s: rendered image %q %v", key, i.Image, err))
		}
		for _, p := range itemPaths {
			if !wellFormedValuePath(p) {
				return d.invalid(fmt.Sprintf("%s: rendered image %q: path %q is not a well-formed dotted path",
					key, i.Image, p))
			}
			for _, prev := range paths {
				if pathsIntersect(p, prev) {
					return d.invalid(fmt.Sprintf("%s: rendered image %q: path %q overlaps path %q, "+
						"which this or another item already writes", key, i.Image, p, prev))
				}
			}
			paths = append(paths, p)
		}
	}
	return nil
}

// checkPinOrBlocker returns the paths r's pin writes. It fails unless r has
// exactly one of a pin and a blocker, the pin has exactly one form and uses
// clearTag only with digest, and the blocker is an https URL with a hostname
// and no credentials.
func (r RenderedImage) checkPinOrBlocker() ([]string, error) {
	switch {
	case r.Pin != nil && r.BlockedBy != nil:
		return nil, stderrors.New("has both pin and blockedBy. Keep one")
	case r.Pin == nil && r.BlockedBy == nil:
		return nil, stderrors.New("needs a pin, or a blockedBy URL when no values path can pin it")
	case r.Pin == nil:
		blockedBy := *r.BlockedBy
		u, err := url.Parse(blockedBy)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			strings.ContainsFunc(blockedBy, unicode.IsSpace) {

			return nil, stderrors.New("blockedBy " + strconv.Quote(blockedBy) +
				" is not an https URL with a hostname and no credentials")
		}
		return nil, nil
	}
	p := r.Pin
	var forms []string
	for _, f := range []*string{p.Reference, p.Digest, p.Tag} {
		if f != nil {
			forms = append(forms, *f)
		}
	}
	switch {
	case len(forms) == 0:
		return nil, stderrors.New("pin names no form. Give one of reference, digest or tag")
	case len(forms) > 1:
		return nil, stderrors.New("pin names several forms. Give one of reference, digest or tag")
	case p.ClearTag != nil && p.Digest == nil:
		return nil, stderrors.New("pin sets clearTag without digest")
	case p.ClearTag != nil:
		forms = append(forms, *p.ClearTag)
	}
	return forms, nil
}

// validRenderedRef returns ref in its fully qualified form, such as
// docker.io/library/nginx:1.27 for nginx:1.27. It rejects a reference that
// does not parse, has no tag, or is already pinned by digest.
func validRenderedRef(ref string) (string, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	if _, ok := named.(reference.Digested); ok {
		return "", stderrors.New("is already pinned by digest. List only images the chart renders by tag")
	}
	if _, ok := named.(reference.Tagged); !ok {
		return "", stderrors.New("needs the tag the chart renders")
	}
	return named.String(), nil
}

// wellFormedValuePath reports whether p is a non-empty dotted path with no
// empty segment and no whitespace.
func wellFormedValuePath(p string) bool {
	return p != "" && !strings.HasPrefix(p, ".") && !strings.HasSuffix(p, ".") && !strings.Contains(p, "..") &&
		!strings.ContainsFunc(p, unicode.IsSpace)
}

// pathsIntersect reports whether dotted paths a and b are equal or one is an
// ancestor of the other.
func pathsIntersect(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}
