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
	"context"
	stderrors "errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
)

// verifyRenderedPins checks the rendered list of the images.yaml entry that
// bom.DeclaredImages.ChartFor selects for c's chart. defaultRender is the
// chart rendered with c's values.yaml alone. The list must name every image
// defaultRender shows that is not pinned by digest, and no image it does not
// show.
//
// The chart is then rendered once more through r, with each pin's own probe
// digest written to its paths in its form. In that render each pin's image
// must appear at the pin's probe digest with the tag its form gives, and be
// the only repository with that digest. A pinned image must no longer render
// by tag, and every image no pin writes must render as in defaultRender.
//
// A reference pin writes its own repository, and within one repository a tag
// pin or a digest pin with clearTag also decides which image renders, so that
// render cannot tell two items whose paths are swapped from two correct ones.
// When it shows no problem and two or more items have a reference pin or
// share a repository with another item, the chart is rendered once for each
// of those items, with the same digests written through that item's pins
// only. Every other image must then render as in defaultRender, so a path
// that sets another image fails.
//
// The check compares the images each render shows, not the value each one
// comes from, so it cannot show that a path sets no workload of another
// image. The rendered bullet of "Declared Images" in
// docs/contributor/component.md says when such a path passes.
//
// It covers the images the BOM lists. A reference with no tag, no digest and
// no registry host, such as busybox, is not in the BOM, so a list cannot name
// it yet. An item for it fails as listed but not rendered. A driver
// descriptor is not checked either. Its operator completes the tag
// with the node OS, so no values path pins one image, and the BOM lists it
// through bom.DriverImage.Qualify.
//
// It returns nil when c has no images.yaml or the entry has no rendered list.
// It returns the errors loading and ChartFor return, the error of a probe
// render that times out or is canceled, and an ErrCodeInvalidRequest error
// naming every mismatch.
func verifyRenderedPins(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	defaultRender []byte) error {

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
	var probed []bom.RenderedImage
	for _, item := range entry.Rendered {
		want := parseRenderedRef(item.Image)
		listed.Insert(want.normalized)
		switch {
		case !rendered.Has(want.normalized):
			problems = append(problems, fmt.Sprintf("image %q is listed but the chart does not render it. "+
				"Remove its item, or correct the image to the reference the chart renders", item.Image))
		case len(item.Pins) > 0:
			probed = append(probed, item)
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
	if len(probed) > 0 {
		probe, probeErr := probeProblems(ctx, repoRoot, c, r, probed, false, defaults)
		if probeErr != nil {
			return probeErr
		}
		problems = append(problems, probe...)
		if len(probe) == 0 {
			alone, aloneErr := probeAloneProblems(ctx, repoRoot, c, r, probed, defaults)
			if aloneErr != nil {
				return aloneErr
			}
			problems = append(problems, alone...)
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

// probePin is one pin of a probed item, with the digest the check writes
// through it.
type probePin struct {
	image  string
	want   renderedRef
	pin    *bom.ImagePin
	digest string
}

// probeAloneProblems renders c once for each item of probed that has a
// reference pin or shares its repository with another item of probed, when two
// or more qualify, writing that item's pins only, and returns the problems of
// those renders. Each problem names the item rendered alone, so none repeats.
// It returns the error of a render that times out or is canceled, and makes no
// further render.
func probeAloneProblems(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	probed []bom.RenderedImage, defaults []renderedRef) ([]string, error) {

	repositories := map[string]int{}
	for _, item := range probed {
		repositories[parseRenderedRef(item.Image).name]++
	}
	var qualifying []bom.RenderedImage
	for _, item := range probed {
		if repositories[parseRenderedRef(item.Image).name] > 1 ||
			slices.ContainsFunc(item.Pins, func(p *bom.ImagePin) bool { return p.Reference != nil }) {

			qualifying = append(qualifying, item)
		}
	}
	if len(qualifying) < 2 {
		return nil, nil
	}
	var problems []string
	for _, item := range qualifying {
		alone, err := probeProblems(ctx, repoRoot, c, r, []bom.RenderedImage{item}, true, defaults)
		if err != nil {
			return nil, err
		}
		problems = append(problems, alone...)
	}
	return problems, nil
}

// probeProblems renders c with each pin of items writing its own probe
// digest, and returns a problem for each pin whose image is not at that
// digest with the tag its form gives or whose digest lands on another
// repository, for each item whose image still renders by tag, and for each
// other image that differs from defaults. alone reports that items is one
// item rendered without the pins of the others, which the messages name. A
// render that fails is a problem, except one that times out or is canceled,
// whose error it returns.
func probeProblems(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	items []bom.RenderedImage, alone bool, defaults []renderedRef) ([]string, error) {

	values, pins := probeValues(items)
	all := make([]string, 0, len(pins))
	for _, p := range pins {
		all = append(all, describePin(p))
	}
	allPins := strings.Join(all, "; ")
	writing := "writing the probe digests"
	if alone {
		writing = fmt.Sprintf("writing only the pins of image %q", items[0].Image)
	}

	in, warnings := helmChartInput(repoRoot, c, values)
	out, err := r.Render(ctx, in)
	switch {
	case ctx.Err() != nil:
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "render with probe digests")
	case stderrors.Is(err, errors.New(errors.ErrCodeTimeout, "")),
		stderrors.Is(err, errors.New(errors.ErrCodeCanceled, "")):
		return nil, err
	case err != nil:
		warnings = append(warnings, err.Error())
	}
	if len(warnings) > 0 {
		return []string{fmt.Sprintf("the chart does not render after %s: %s. Check the path and form of each "+
			"pin: %s", writing, strings.Join(warnings, "; "), allPins)}, nil
	}
	refs, err := renderedRefs(out)
	if err != nil {
		return []string{fmt.Sprintf("read images of the render after %s: %v. Check the path and form of each "+
			"pin: %s", writing, err, allPins)}, nil
	}

	var problems []string
	pinned := sets.New[string]()
	probes := sets.New[string]()
	for i, p := range pins {
		pinned.Insert(p.want.normalized)
		probes.Insert(p.digest)
		var matched, wrongTag, others []string
		for _, ref := range refs {
			switch {
			case ref.digest != p.digest:
			case ref.name != p.want.name:
				others = append(others, ref.name)
			case tagFits(p.pin, p.want.tag, ref.tag):
				matched = append(matched, ref.raw)
			default:
				wrongTag = append(wrongTag, ref.raw)
			}
		}
		switch {
		case len(wrongTag) > 0:
			problems = append(problems, fmt.Sprintf("%s: writing probe digest %s renders %s, a tag the form does "+
				"not give. Check the pin's form, and that a clearTag path is the value the chart reads for the tag",
				all[i], p.digest, strings.Join(wrongTag, ", ")))
		case len(matched) == 0:
			problems = append(problems, fmt.Sprintf("%s: writing probe digest %s does not render the image at "+
				"that digest. Point the pin at a value the chart reads for this image, in the form that value "+
				"takes", all[i], p.digest))
		}
		if len(others) > 0 {
			slices.Sort(others)
			problems = append(problems, fmt.Sprintf("%s: probe digest %s also lands on %s. Pin with a value only "+
				"this image reads", all[i], p.digest, strings.Join(slices.Compact(others), ", ")))
		}
	}
	probedRefs := normalizedSet(refs)
	for _, item := range items {
		if !probedRefs.Has(parseRenderedRef(item.Image).normalized) {
			continue
		}
		if alone {
			problems = append(problems, fmt.Sprintf("image %q still renders by tag after %s. A path of one of "+
				"these pins sets another image, or a value that renders it has no pin: %s", item.Image, writing,
				allPins))
		} else {
			problems = append(problems, fmt.Sprintf("image %q still renders by tag after writing a probe digest "+
				"through each of its pins. Add a pin for every value that renders it", item.Image))
		}
	}
	for _, ref := range defaults {
		if pinned.Has(ref.normalized) || probedRefs.Has(ref.normalized) {
			continue
		}
		if alone {
			problems = append(problems, fmt.Sprintf("%s changes image %q, so a path of one of these pins sets "+
				"that image: %s. Point each pin at a value only its own image reads", writing, ref.raw, allPins))
		} else {
			problems = append(problems, fmt.Sprintf("image %q, which no pin writes, is gone after writing the "+
				"probe digests. One of these pins also sets it: %s", ref.raw, allPins))
		}
	}
	defaultRefs := normalizedSet(defaults)
	for _, ref := range refs {
		if !probes.Has(ref.digest) && !defaultRefs.Has(ref.normalized) {
			problems = append(problems, fmt.Sprintf("%s renders image %q, which the default render does not "+
				"show. Check the path and form of each pin: %s", writing, ref.raw, allPins))
		}
	}
	return problems, nil
}

// probeValues returns the values that write each pin's own probe digest
// through every pin of items, and those pins.
func probeValues(items []bom.RenderedImage) (map[string]any, []probePin) {
	values := map[string]any{}
	var pins []probePin
	for _, item := range items {
		want := parseRenderedRef(item.Image)
		for i, pin := range item.Pins {
			p := probePin{image: item.Image, want: want, pin: pin, digest: probeDigest(item.Image, i)}
			one := bom.RenderedImage{Image: item.Image, Pins: []*bom.ImagePin{pin}}
			for valuePath, v := range one.PinValues(p.digest) {
				pkgcomponent.SetValueByPath(values, valuePath, v)
			}
			pins = append(pins, p)
		}
	}
	return values, pins
}

// tagFits reports whether rendered, the tag of an image rendered at its probe
// digest, is the tag pin's form gives an image tagged tag. The reference
// form and the digest form with clearTag give no tag, the tag form keeps the
// tag, and the digest form alone may do either.
func tagFits(pin *bom.ImagePin, tag, rendered string) bool {
	switch {
	case pin.Tag != nil:
		return rendered == tag
	case pin.Digest != nil && pin.ClearTag == nil:
		return rendered == "" || rendered == tag
	}
	return rendered == ""
}

// describePin names p's image and every path its pin writes.
func describePin(p probePin) string {
	form, valuePath := p.pin.Form()
	s := fmt.Sprintf("image %q with pin %s %s", p.image, form, valuePath)
	if p.pin.ClearTag != nil {
		s += " and clearTag " + *p.pin.ClearTag
	}
	return s
}

// probeDigest returns the digest the check writes through pin i of image's
// item. It is derived from both, so each pin gets its own digest and every
// run writes the same.
func probeDigest(image string, i int) string {
	return digest.FromString("aicr-bom-probe " + image + " " + strconv.Itoa(i)).String()
}

// renderedRef is an image reference as rendered, with the parts the check
// compares. normalized is the fully qualified reference with latest added to
// a reference that has no tag or digest, and listed is raw with that latest
// added, the form a rendered item names it by. err is set when raw does not
// parse.
type renderedRef struct {
	raw, normalized, listed, name, tag, digest string
	err                                        error
}

// parseRenderedRef returns raw split into its parts. A raw that does not
// parse is its own name and normalized and listed form, with no tag or
// digest and with err set.
func parseRenderedRef(raw string) renderedRef {
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return renderedRef{raw: raw, normalized: raw, listed: raw, name: raw, err: err}
	}
	listed := raw
	if reference.IsNameOnly(named) {
		listed += ":latest"
	}
	named = reference.TagNameOnly(named)
	ref := renderedRef{raw: raw, normalized: named.String(), listed: listed, name: named.Name()}
	if t, ok := named.(reference.Tagged); ok {
		ref.tag = t.Tag()
	}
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
