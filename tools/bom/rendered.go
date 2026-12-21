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
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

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
// digest written to its paths in its form, and the two renders are compared
// site by site, as bom.ExtractImageSitesFromYAML keys them. Each site that
// carries a probe digest must have held that pin's image in defaultRender and
// show it with the tag the pin's form gives. Each site that held a pinned
// image must carry the digest of one of that image's pins, and every other
// site must render as in defaultRender. So a path that sets an image value of
// another image fails, even when that image still renders elsewhere. The pins
// are written together, as a bundle would write them, so the check shows what
// writing every pin does to each value, not what one pin does without the
// others, such as set a value another image reads only when its own pin is
// absent. A chart whose render has a YAML alias or merge key fails, since its
// sites cannot be read.
//
// It covers the images the BOM lists. A reference with no tag, no digest and
// no registry host, such as busybox, is not in the BOM, so a list cannot name
// it yet. An item for it fails as listed but not rendered. A driver
// descriptor is not checked either. Its operator completes the tag
// with the node OS, so no values path pins one image, and the BOM lists it
// through bom.DriverImage.Qualify. Only image values are compared, so the env,
// flag and imageTag values a launched template reads, which are resolved only
// against defaultRender, are not, and a pin that changes one is not caught.
//
// It returns nil when c has no images.yaml or the entry has no rendered list.
// It returns the errors loading and ChartFor return, the error of a probe
// render that times out or is canceled, and an ErrCodeInvalidRequest error
// naming every mismatch between the list and the default render, and the
// first maxProbeProblems problems of the probe render, counting the rest.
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

	// A list with no pins makes no probe render, so it needs only the image
	// set, which reads a render whose sites cannot be read.
	var defaultSites map[string]string
	var defaultLists map[string][]string
	var images []string
	if slices.ContainsFunc(entry.Rendered, func(item bom.RenderedImage) bool { return len(item.Pins) > 0 }) {
		defaultSites, defaultLists, err = extractSites(defaultRender)
		images = slices.Collect(maps.Values(defaultSites))
	} else {
		var set bom.ImageSet
		set, err = bom.ExtractImageSetFromYAML(defaultRender)
		images = set.Images
	}
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest, scope+": read images of the default render", err,
			map[string]any{componentContextKey: c.Name})
	}
	defaults := imageRefs(images)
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
		probe, probeErr := probeProblems(ctx, repoRoot, c, r, probed, defaultSites, defaultLists)
		if probeErr != nil {
			return probeErr
		}
		problems = append(problems, probe...)
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"%s: the rendered list in recipes/components/%s/%s does not match the chart:\n  - %s",
		scope, c.Name, bom.DeclaredImagesFile, strings.Join(problems, "\n  - ")),
		map[string]any{componentContextKey: c.Name})
}

// maxProbeProblems caps the problems probeProblems reports one by one, so a
// chart that changes many values the same way still reports a bounded error.
const maxProbeProblems = 20

// extractSites reads the sites of a default render and the lists that place
// them by position.
var extractSites = bom.ExtractImageSitesWithListsFromYAML

// probePin is one pin of a probed item, with the digest the check writes
// through it.
type probePin struct {
	image  string
	want   renderedRef
	pin    *bom.ImagePin
	digest string
}

// probeProblems renders c with each pin of probed writing its own probe
// digest, and compares that render with defaultSites site by site. It returns
// a problem for each list in which ambiguousPins finds pinned images placed by
// position in defaultLists, for each site that carries a probe digest but held
// another image, or none, in the default render, or shows it with a reference
// the pin's form does not give, for each pin whose digest lands on no site,
// for each site that held a pinned image and carries none of its pins'
// digests, and for each other site whose image changed. Sites compare by
// normalized reference, so a respelling of the same image is no change. It
// reports the first maxProbeProblems of these, counts the rest, and names the
// pins once. A render that fails is a problem, except one that times out or
// is canceled, whose error it returns.
func probeProblems(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	probed []bom.RenderedImage, defaultSites map[string]string, defaultLists map[string][]string) ([]string, error) {

	values, pins := probeValues(probed)
	all := make([]string, 0, len(pins))
	byDigest := map[string]int{}
	pinned := sets.New[string]()
	for i, p := range pins {
		all = append(all, describePin(p))
		byDigest[p.digest] = i
		pinned.Insert(p.want.normalized)
	}
	allPins := strings.Join(all, "; ")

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
		return []string{fmt.Sprintf("the chart does not render with a probe digest written to each pin path: %s. "+
			"Check the path and form of each pin: %s", strings.Join(warnings, "; "), allPins)}, nil
	}
	sites, err := bom.ExtractImageSitesFromYAML(out)
	if err != nil {
		return []string{fmt.Sprintf("read images of the render with probe digests: %v. Check the path and form of "+
			"each pin: %s", err, allPins)}, nil
	}

	var problems []string
	omitted := 0
	report := func(format string, args ...any) {
		if len(problems) == maxProbeProblems {
			omitted++
			return
		}
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	ambiguousPins(pinned, defaultSites, defaultLists, report)
	namePins := false
	landed := make([]bool, len(pins))
	keys := sets.List(sets.KeySet(defaultSites).Union(sets.KeySet(sites)))
	for _, site := range keys {
		before, inDefault := defaultSites[site]
		after, inProbe := sites[site]
		was, now := parseRenderedRef(before), parseRenderedRef(after)
		if i, ok := byDigest[now.digest]; inProbe && ok {
			p := pins[i]
			landed[i] = true
			switch {
			case !inDefault:
				report("%s: writing probe digest %s renders %s at %s, which shows "+
					"no image in the default render. Point the pin at the value that renders this image, and check "+
					"that the chart does not derive any part of the site, such as an object's apiVersion, kind, "+
					"namespace or name, a list element's name, an env or flag name, or a map key, from the image "+
					"reference",
					all[i], p.digest, after, site)
			case was.normalized != p.want.normalized:
				report("%s: writing probe digest %s renders %s at %s, which held "+
					"image %q in the default render. The path sets that image, so point the pin at a value only "+
					"its own image reads", all[i], p.digest, after, site, before)
			case now.name != p.want.name || !tagFits(p.pin, p.want.tag, now.tag):
				report("%s: writing probe digest %s renders %s at %s, a reference "+
					"the form does not give. Check the pin's form, and that a clearTag path is the value the chart "+
					"reads for the tag", all[i], p.digest, after, site)
			}
			continue
		}
		same := inProbe && now.normalized == was.normalized
		switch {
		case inDefault && pinned.Has(was.normalized) && same:
			report("image %q at %s still renders %q after writing a probe digest "+
				"through each of its pins. Add a pin for the value that renders it there", before, site, after)
		case inDefault && pinned.Has(was.normalized):
			report("image %q at %s renders %s after writing a probe digest through "+
				"each of its pins, not one of their digests. Check the path and form of each pin", before, site,
				shown(after, inProbe))
			namePins = true
		case inDefault && !same:
			report("image %q at %s, which no pin writes, renders %s after writing "+
				"the probe digests. One of the pins also sets it", before, site, shown(after, inProbe))
			namePins = true
		case !inDefault:
			report("writing the probe digests renders image %q at %s, which shows "+
				"no image in the default render. Check the path and form of each pin", after, site)
			namePins = true
		}
	}
	for i, p := range pins {
		if !landed[i] {
			report("%s: writing probe digest %s does not render the image at that "+
				"digest. Point the pin at a value the chart reads for this image, in the form that value takes",
				all[i], p.digest)
		}
	}
	if omitted > 0 {
		problems = append(problems, fmt.Sprintf("%d more problems like these", omitted))
	}
	if namePins {
		problems = append(problems, "the pins written: "+allPins)
	}
	return problems, nil
}

// ambiguousPins reports, through report, each list in which the default
// render places two or more images of pinned, a set of normalized references,
// by position, whatever their repositories. lists holds, for each site, the
// lists that place it by position, outermost first. Each set of images is
// reported once, at the outermost list that holds two or more of them. If
// such a list changes order, an image can move to another element while each
// position still shows the image it held, so the probe cannot tell whether
// each pin reaches its own image.
func ambiguousPins(pinned sets.Set[string], defaultSites map[string]string, lists map[string][]string,
	report func(format string, args ...any)) {

	inList := map[string]sets.Set[string]{}
	var pinnedSites []string
	for site, image := range defaultSites {
		normalized := parseRenderedRef(image).normalized
		if !pinned.Has(normalized) || len(lists[site]) == 0 {
			continue
		}
		pinnedSites = append(pinnedSites, site)
		for _, l := range lists[site] {
			if inList[l] == nil {
				inList[l] = sets.New[string]()
			}
			inList[l].Insert(normalized)
		}
	}
	outermost := sets.New[string]()
	for _, site := range pinnedSites {
		for _, l := range lists[site] {
			if inList[l].Len() > 1 {
				outermost.Insert(l)
				break
			}
		}
	}
	for _, l := range sets.List(outermost) {
		report("pinned images %s are placed by position in %s, so the probe cannot tell whether each pin reaches "+
			"its own image if the chart reorders that list. Pin one of them, and give the others a blockedBy URL "+
			"for the upstream issue asking the chart to name those entries",
			strings.Join(quoteAll(sets.List(inList[l])), " and "), l)
	}
}

// quoteAll returns each of s quoted.
func quoteAll(s []string) []string {
	out := make([]string, 0, len(s))
	for _, v := range s {
		out = append(out, strconv.Quote(v))
	}
	return out
}

// shown names the reference a render shows at a site, or says it shows none.
func shown(ref string, ok bool) string {
	if !ok {
		return "no image"
	}
	return strconv.Quote(ref)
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
	n, err := bom.ParseNormalizedImageRef(raw)
	if err != nil {
		return renderedRef{raw: raw, normalized: raw, listed: raw, name: raw, err: stderrors.Unwrap(err)}
	}
	listed := raw
	if n.LatestAdded {
		listed += ":latest"
	}
	return renderedRef{raw: raw, normalized: n.Normalized, listed: listed, name: n.Name, tag: n.Tag, digest: n.Digest}
}

// imageRefs returns images, each once, sorted as written.
func imageRefs(images []string) []renderedRef {
	images = sets.List(sets.New(images...))
	refs := make([]renderedRef, 0, len(images))
	for _, i := range images {
		refs = append(refs, parseRenderedRef(i))
	}
	return refs
}

// normalizedSet returns the normalized forms of refs.
func normalizedSet(refs []renderedRef) sets.Set[string] {
	s := sets.New[string]()
	for _, r := range refs {
		s.Insert(r.normalized)
	}
	return s
}
