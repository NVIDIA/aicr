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
	"reflect"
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
// site by site, as bom.ExtractImageSitesFromYAML keys them, and in order at a
// site that holds several images. Each image that carries a probe digest must
// take the place of that pin's image in defaultRender and have the tag the
// pin's form gives. Each place that held a pinned image must carry the digest
// of one of that image's pins, and every other place must render as in
// defaultRender. So a path that sets an image value of another image fails,
// even when that image still renders elsewhere. The pins are written together,
// so the check shows what writing every pin does to each value, not what one
// pin does without the others, such as set a value another image reads only
// when its own pin is absent. A list with pins fails for a render whose sites
// cannot be read, such as one with a YAML alias in an object that has an image,
// and for a chart whose sites differ from one render to the next, such as an
// object with a random name.
//
// It covers the images the BOM lists. A reference with no tag, no digest and
// no registry host, such as busybox, is in the BOM only as a container's
// image, and its item names it at latest. Elsewhere an item for it fails as
// listed but not rendered. A driver descriptor is not checked. Its operator
// completes the tag with the node OS, so no values path pins one image, and
// the BOM lists it through bom.DriverImage.Qualify. A launched template is
// never resolved with the pins written, so a pin that changes what one
// resolves to is not caught.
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

	defaults, err := renderedRefs(defaultRender)
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest, scope+": read images of the default render", err,
			map[string]any{componentContextKey: c.Name})
	}
	var problems []string
	rendered := normalizedSet(defaults)
	listed := sets.New[string]()
	var probed []bom.PinnableImage
	for _, item := range entry.Rendered {
		want := parseRenderedRef(item.Image)
		listed.Insert(want.normalized)
		switch {
		case !rendered.Has(want.normalized):
			problems = append(problems, fmt.Sprintf("image %q is listed but the chart does not render it. "+
				"Remove its item, or correct the image to the reference the chart renders", item.Image))
		case len(item.Pins) > 0:
			probed = append(probed, item.PinnableImage())
		}
	}
	// The render can spell one image several ways, such as busybox:1.36 and
	// docker.io/library/busybox:1.36, and an item covers every spelling.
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
		probe, probeErr := probeProblems(ctx, repoRoot, c, r, probed, defaultRender)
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

// probePin is one pin of a probed item, with the digest the check writes
// through it.
type probePin struct {
	image  string
	want   renderedRef
	pin    *bom.ImagePin
	digest string
}

// probeProblems renders c with each pin of probed writing its own probe
// digest, and compares that render with defaultRender place by place, as
// placedImages pairs them. Images compare by normalized reference, so a
// respelling of the same image is no change. When the sites of either render
// cannot be read, that is the one problem it returns. Otherwise it returns a
// problem for each of these, in this order:
//   - a list in which ambiguousPins finds pinned images placed by position;
//   - a pin whose digest lands on no place;
//   - a place that carries a probe digest but held another image, or none, in
//     the default render, or shows it with a reference the pin's form does not
//     give, a place that held a pinned image and carries none of its pins'
//     digests, and any other place whose image changed, by site.
//
// It reports the first maxProbeProblems of these and counts the rest. When one
// of them is not a single pin's, the last line names every pin. It returns the
// error of a render that times out or is canceled.
func probeProblems(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	probed []bom.PinnableImage, defaultRender []byte) ([]string, error) {

	defaultSites, err := bom.ExtractImageSitesFromYAML(defaultRender)
	if err != nil {
		return []string{fmt.Sprintf("read image sites of the default render: %v. No pin can be checked for this "+
			"chart, so give each item a blockedBy URL for the upstream issue asking the chart to change that document",
			err)}, nil
	}

	values, pins := probeValues(probed)
	all := make([]string, 0, len(pins))
	byDigest := map[string]int{}
	pinned := map[string]string{} // each pinned image as listed, by its normalized form
	for i, p := range pins {
		all = append(all, describePin(p))
		byDigest[p.digest] = i
		pinned[p.want.normalized] = p.image
	}
	allPins := strings.Join(all, "; ")

	sites, problem, err := probeSites(ctx, repoRoot, c, r, values)
	if err != nil {
		return nil, err
	}
	if problem != "" {
		return []string{problem + ". Check the path and form of each pin: " + allPins}, nil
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
	ambiguousPins(pinned, defaultSites, report)
	landed := sets.New[string]()
	for _, s := range sites {
		for _, image := range s.Images {
			landed.Insert(parseRenderedRef(image).digest)
		}
	}
	for i, p := range pins {
		if !landed.Has(p.digest) {
			report("%s: writing probe digest %s does not render the image at that "+
				"digest. Point the pin at a value the chart reads for this image, in the form that value takes",
				all[i], p.digest)
		}
	}
	namePins := false
	for _, placed := range placedImages(defaultSites, sites) {
		at, before, after := placed.at, placed.before, placed.after
		was, now := parseRenderedRef(before), parseRenderedRef(after)
		if i, ok := byDigest[now.digest]; ok {
			p := pins[i]
			switch {
			case before == "":
				report("%s: writing probe digest %s renders %s at %s, which shows "+
					"no image in the default render. Point the pin at the value that renders this image, and check "+
					"that the chart does not derive any part of the site, such as an object's apiVersion, kind, "+
					"namespace or name, a list element's name, an env or flag name, or a map key, from the image "+
					"reference",
					all[i], p.digest, after, at)
			case was.normalized != p.want.normalized:
				report("%s: writing probe digest %s renders %s at %s, which held "+
					"image %q in the default render. The path sets that image, so point the pin at a value only "+
					"its own image reads", all[i], p.digest, after, at, before)
			case now.name != p.want.name || !tagFits(p.pin, p.want.tag, now.tag):
				report("%s: writing probe digest %s renders %s at %s, a reference "+
					"the form does not give. Check the pin's form, and that a clearTag path is the value the chart "+
					"reads for the tag", all[i], p.digest, after, at)
			}
			continue
		}
		_, held := pinned[was.normalized]
		same := now.normalized == was.normalized
		switch {
		case before == "":
			report("writing the probe digests renders image %q at %s, which shows "+
				"no image in the default render. Check the path and form of each pin", after, at)
			namePins = true
		case held && same:
			report("image %q at %s still renders %q after writing a probe digest "+
				"through each of its pins. Add a pin for the value that renders it there", before, at, after)
		case held:
			report("image %q at %s renders %s after writing a probe digest through "+
				"each of its pins, not one of their digests. Check the path and form of each pin", before, at,
				shown(after))
			namePins = true
		case !same:
			report("image %q at %s, which no pin writes, renders %s after writing "+
				"the probe digests. One of the pins also sets it", before, at, shown(after))
			namePins = true
		}
	}
	if omitted > 0 {
		problems = append(problems, fmt.Sprintf("and %d more", omitted))
	}
	if namePins {
		problems = append(problems, "the pins written: "+allPins+". If none of them explains a change above, check "+
			"that the site is the same in every render of the chart, which an object with a random name is not")
	}
	return problems, nil
}

// probeSites returns the image sites of c rendered with values. When c does
// not render, renders with a warning, or renders sites that cannot be read, it
// returns the problem in place of the sites. It returns an error only when the
// render times out or is canceled.
func probeSites(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	values map[string]any) (sites map[string]bom.ImageSite, problem string, err error) {

	in, warnings := helmChartInput(repoRoot, c, values)
	out, err := r.Render(ctx, in)
	switch {
	case ctx.Err() != nil:
		return nil, "", errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "render with probe digests")
	case stderrors.Is(err, errors.New(errors.ErrCodeTimeout, "")),
		stderrors.Is(err, errors.New(errors.ErrCodeCanceled, "")):
		return nil, "", err
	case err != nil:
		warnings = append(warnings, err.Error())
	}
	if len(warnings) > 0 {
		return nil, "the chart does not render with a probe digest written to each pin path: " +
			strings.Join(warnings, "; "), nil
	}
	if sites, err = bom.ExtractImageSitesFromYAML(out); err != nil {
		return nil, fmt.Sprintf("read images of the render with probe digests: %v", err), nil
	}
	return sites, "", nil
}

// placedImage is the image at one place of the default render and of the probe
// render, each "" when that render shows none there. at is the site, with the
// image's place among those at the site when it holds several.
type placedImage struct {
	at, before, after string
}

// placedImages pairs the images of the two renders by site, and by their order
// at a site that holds several, sorted by site.
func placedImages(defaultSites, sites map[string]bom.ImageSite) []placedImage {
	var out []placedImage
	for _, site := range sets.List(sets.KeySet(defaultSites).Union(sets.KeySet(sites))) {
		before, after := defaultSites[site].Images, sites[site].Images
		n := max(len(before), len(after))
		for i := range n {
			p := placedImage{at: site}
			if n > 1 {
				p.at = fmt.Sprintf("%s (image %d of %d)", site, i+1, n)
			}
			if i < len(before) {
				p.before = before[i]
			}
			if i < len(after) {
				p.after = after[i]
			}
			out = append(out, p)
		}
	}
	return out
}

// ambiguousPins reports, through report, each list in which the default
// render places two or more images of pinned by position, whatever their
// repositories. pinned holds each image as the rendered list names it, keyed
// by its normalized reference. A site that holds several images is such a list
// too. Each set of images is reported once, at the outermost list that holds
// two or more of them. If such a list changes order, an image can move to
// another element while each position still shows the image it held, so the
// probe cannot tell whether each pin reaches its own image.
func ambiguousPins(pinned map[string]string, defaultSites map[string]bom.ImageSite,
	report func(format string, args ...any)) {

	inList := map[string]sets.Set[string]{}
	var placed [][]string // the lists of each site that holds a pinned image
	for site, s := range defaultSites {
		found := sets.New[string]()
		for _, image := range s.Images {
			if listed, ok := pinned[parseRenderedRef(image).normalized]; ok {
				found.Insert(listed)
			}
		}
		if found.Len() == 0 {
			continue
		}
		lists := s.Lists
		if len(s.Images) > 1 {
			lists = append(slices.Clip(lists), site)
		}
		for _, l := range lists {
			inList[l] = inList[l].Union(found)
		}
		placed = append(placed, lists)
	}
	outermost := sets.New[string]()
	for _, lists := range placed {
		if i := slices.IndexFunc(lists, func(l string) bool { return inList[l].Len() > 1 }); i >= 0 {
			outermost.Insert(lists[i])
		}
	}
	for _, l := range sets.List(outermost) {
		report("pinned images \"%s\" are placed by position in %s, so the probe cannot tell whether each pin reaches "+
			"its own image if the chart reorders that list. Pin one of them, and give the others a blockedBy URL "+
			"for the upstream issue asking the chart to name those entries",
			strings.Join(sets.List(inList[l]), `" and "`), l)
	}
}

// shown quotes ref, or says a render shows no image when ref is empty.
func shown(ref string) string {
	if ref == "" {
		return "no image"
	}
	return strconv.Quote(ref)
}

// probeValues returns the values that write each pin's own probe digest
// through every pin of items, and those pins, with a pin that several items
// share once.
func probeValues(items []bom.PinnableImage) (map[string]any, []probePin) {
	values := map[string]any{}
	var pins []probePin
	written := map[string]int{} // the number of pins of each image in pins
	for _, item := range items {
		want := parseRenderedRef(item.Image)
		for _, pin := range item.Pins {
			shared := func(p probePin) bool { return p.image == item.Image && reflect.DeepEqual(p.pin, pin) }
			if slices.ContainsFunc(pins, shared) {
				continue
			}
			p := probePin{image: item.Image, want: want, pin: pin, digest: probeDigest(item.Image, written[item.Image])}
			written[item.Image]++
			one := bom.PinnableImage{Image: item.Image, Pins: []*bom.ImagePin{pin}}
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
// tag, and the sha256Hex form and the digest form alone may do either.
func tagFits(pin *bom.ImagePin, tag, rendered string) bool {
	switch {
	case pin.Tag != nil:
		return rendered == tag
	case pin.SHA256Hex != nil, pin.Digest != nil && pin.ClearTag == nil:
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

// probeDigest returns the digest the check writes through pin i of image,
// counted across its items. It is derived from both, so each pin gets its own
// digest and every run writes the same.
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
