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

package main

import (
	"fmt"
	"path"
	"strings"

	"github.com/distribution/reference"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
)

// verifyRenderedPins checks the rendered list of the images.yaml entry that
// bom.DeclaredImages.ChartFor selects for c's chart. defaultRender is the
// chart rendered with c's values.yaml alone. The list must name every image
// defaultRender shows that is not pinned by digest, and no image it does not
// show.
//
// It covers the images the BOM lists. A reference with no tag, no digest and
// no registry host, such as busybox, is not in the BOM, so a list cannot name
// it yet. An item for it fails as listed but not rendered. A driver
// descriptor is not checked either. Its operator completes the tag
// with the node OS, so no values path pins one image, and the BOM lists it
// through bom.DriverImage.Qualify.
//
// It returns nil when c has no images.yaml or the entry has no rendered list.
// It returns the errors loading and ChartFor return, and an
// ErrCodeInvalidRequest error naming every mismatch.
func verifyRenderedPins(repoRoot string, c component, defaultRender []byte) error {
	d, found, err := loadDeclaredImages(repoRoot, c.Name)
	if err != nil || !found {
		return err
	}
	entry, err := d.ChartFor(c.Helm.DefaultRepository, c.effectiveChart(), c.Helm.DefaultVersion)
	if err != nil {
		return err
	}
	if len(entry.Rendered) == 0 {
		return nil
	}
	scope := fmt.Sprintf("component %q chart %s %s@%s", c.Name, c.Helm.DefaultRepository,
		path.Base(c.effectiveChart()), c.Helm.DefaultVersion)

	defaults, err := renderedRefs(defaultRender)
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest, scope+": read images of the default render", err,
			map[string]any{componentContextKey: c.Name})
	}
	var problems []string
	rendered := normalizedSet(defaults)
	listed := sets.New[string]()
	for _, item := range entry.Rendered {
		want := parseRenderedRef(item.Image)
		listed.Insert(want.normalized)
		if !rendered.Has(want.normalized) {
			problems = append(problems, fmt.Sprintf("image %q is listed but the chart does not render it. "+
				"Remove its item, or correct the image to the reference the chart renders", item.Image))
		}
	}
	// The render can spell one image several ways, such as busybox:1.36 and
	// docker.io/library/busybox:1.36, and the list takes one item for it.
	unlisted := sets.New[string]()
	for _, ref := range defaults {
		if ref.err != nil {
			problems = append(problems, fmt.Sprintf("the chart renders %q, which is not a valid image reference "+
				"(%v). Fix the values that build it", ref.raw, ref.err))
			continue
		}
		if ref.digest == "" && !listed.Has(ref.normalized) && !unlisted.Has(ref.normalized) {
			unlisted.Insert(ref.normalized)
			problems = append(problems, fmt.Sprintf("the chart renders image %q, which the list does not name. "+
				"Add an item for %q with the values path that pins it, or a blockedBy URL", ref.raw, ref.listed))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"%s: the rendered list in recipes/components/%s/%s does not match the chart:\n  - %s",
		scope, c.Name, bom.DeclaredImagesFile, strings.Join(problems, "\n  - ")),
		map[string]any{componentContextKey: c.Name})
}

// renderedRef is an image reference as rendered, with the parts the check
// compares. normalized is the fully qualified reference with latest added to
// a reference that has no tag or digest, and listed is raw with that latest
// added, the form a rendered item names it by. err is set when raw does not
// parse.
type renderedRef struct {
	raw, normalized, listed, digest string
	err                             error
}

// parseRenderedRef returns raw split into its parts. A raw that does not
// parse is its own normalized and listed form, with no digest and with err
// set.
func parseRenderedRef(raw string) renderedRef {
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return renderedRef{raw: raw, normalized: raw, listed: raw, err: err}
	}
	listed := raw
	if reference.IsNameOnly(named) {
		listed += ":latest"
	}
	named = reference.TagNameOnly(named)
	ref := renderedRef{raw: raw, normalized: named.String(), listed: listed}
	if d, ok := named.(reference.Digested); ok {
		ref.digest = d.Digest().String()
	}
	return ref
}

// renderedRefs returns the images in render other than driver descriptors,
// sorted as written.
func renderedRefs(render []byte) ([]renderedRef, error) {
	set, err := bom.ExtractImageSetFromYAML(render)
	if err != nil {
		return nil, err
	}
	refs := make([]renderedRef, 0, len(set.Images))
	for _, i := range set.Images {
		refs = append(refs, parseRenderedRef(i))
	}
	return refs, nil
}

// normalizedSet returns the normalized forms of refs.
func normalizedSet(refs []renderedRef) sets.Set[string] {
	s := sets.New[string]()
	for _, r := range refs {
		s.Insert(r.normalized)
	}
	return s
}
