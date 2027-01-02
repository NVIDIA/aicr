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
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/oci"
)

// imageDigestResolver looks up the digest each image tag points at.
type imageDigestResolver interface {
	// ResolveAll returns one result per reference in refs, in the order of
	// refs. References that normalize to one image get the same digest or
	// error.
	ResolveAll(ctx context.Context, refs []string) []oci.ImageDigest
}

// unpinnedKind names why the plan leaves an image on a tag. Its values are
// stable, so a caller can decide from them whether an image refuses a bundle
// or only warns.
type unpinnedKind string

// unpinnedKind values:
//   - unpinnedBlockedUpstream: an item the plan uses for the image carries a
//     blockedBy URL, the upstream issue that blocks pinning it.
//   - unpinnedNotListed: no item names the image at the tag the render shows,
//     even when one names its repository at another tag, or each that does has
//     an enabledBy the values do not turn on.
//   - unpinnedLookupFailed: an item the plan uses for the image has pins, and
//     the lookup gave no digest they can hold.
//   - unpinnedInvalidReference: the render shows a string where an image is
//     expected that is not a valid image reference. Outside a container it has a
//     tag, a digest or a registry host.
const (
	unpinnedBlockedUpstream  unpinnedKind = "blocked-upstream"
	unpinnedNotListed        unpinnedKind = "not-listed"
	unpinnedLookupFailed     unpinnedKind = "lookup-failed"
	unpinnedInvalidReference unpinnedKind = "invalid-reference"
)

// imagePinPlan says which images a component's rendered chart shows by tag
// and how each is to be handled. It leaves out driver descriptors and, outside
// a container, a reference with no tag, no digest and no registry host, such as
// busybox. An image the render shows by digest, with or without a tag, needs no
// pin and is in neither list. An image is in both when the plan uses an item
// whose pins can hold its digest and another with a blockedBy or with pins that
// cannot.
type imagePinPlan struct {
	// Pins holds the items to pin, in the order the images.yaml rendered list
	// names them. The items of one image have the same Digest.
	Pins []plannedPin
	// Unpinned holds the images that stay on a tag, sorted by Reference. An
	// image the plan uses several items for is in it once for each different
	// blockedBy of those items, and at most once for a failed lookup, with the
	// reason of the first item that failed.
	Unpinned []unpinnedImage
}

// plannedPin is an item to pin. Writing it replaces the scalar, null or
// absent value at each path of Item.Pins. Digest is what the tag of
// Item.Image pointed at when the plan was built. A tag can move, so a later
// lookup can return another digest.
//
// A pin says what to write, not that writing it leaves no site on the tag or
// overwrites no value the bundle's values chose. The render does not say
// which values path renders which reference, so another site can render the
// same tag, and a path of Item.Pins can hold an override. The caller must
// check the value at each path before writing, and plan the render made after
// writing, where an image still planned as a pin stays on its tag.
type plannedPin struct {
	Item   bom.PinnableImage
	Digest string
	// OtherForms holds, for an item with more than one pin or one of several
	// items the plan uses for its image, each reference the render shows for
	// the item's repository other than Item.Image, as the render spells it
	// and sorted, such as another tag or a digest. Each may come from a path
	// of Item.Pins that the bundle's values override, or from another item or
	// site. It names no reference in another repository, such as a mirror, so
	// an empty OtherForms does not show that the paths hold no override.
	OtherForms []string
}

// unpinnedImage is an image the plan leaves on a tag. Reference is the image
// as the render spells it, or for unpinnedInvalidReference the string the
// render gives where an image is expected. Reason says why. It quotes no
// content of the render other than Reference. The Reason of an
// unpinnedLookupFailed image also holds the lookup error's text, which can
// come from the registry.
type unpinnedImage struct {
	Reference string
	Kind      unpinnedKind
	Reason    string
	// BlockedBy is the blockedBy URL of an unpinnedBlockedUpstream image.
	BlockedBy string
	// Err is the lookup error of an unpinnedLookupFailed image. When the
	// resolver returned no error, it is an ErrCodeInternal error for a digest
	// digestform.IsAccepted refuses, and an ErrCodeInvalidRequest error for
	// another digest the pins of an item of the image cannot hold.
	Err error
}

// planImagePins returns the digest pin plan for the images that rendered
// shows. rendered must be the chart rendered with values, the values the bundle
// ships, since overlays and user overrides can drop a listed image, add one
// the list does not name, change a tag, or set a digest. An empty rendered
// gives an empty plan. items must come from the rendered list
// bom.ParseDeclaredImages returns for the chart, and is not checked again. A
// nil or empty items records no image.
//
// References are compared in normalized form, so busybox:1.36 and
// docker.io/library/busybox:1.36 are one image, and a reference with no tag
// is read at latest. The plan uses the items that name an image the render
// shows by tag, at that tag, and whose enabledBy bom.GateOn finds on in values.
// Each is a pin when its pins can hold the digest found for the image. The
// image is unpinned when an item has no pins or pins that cannot hold the
// digest, when no digest is found or when the plan uses no item, with the kind
// that says why. A failed lookup, including a result with no error and a digest
// the item's pins cannot hold, is an unpinnedLookupFailed image, not an error.
// An item whose image the render does not show is ignored.
// resolver is called once, with the image of each item to pin, and not at all
// when no image needs a lookup. The plan writes no values and logs nothing.
//
// It returns an error, and no plan, when:
//   - ctx has ended before the plan starts or by the time the lookups
//     return, with ErrCodeCanceled when it was canceled and ErrCodeTimeout
//     when its deadline passed,
//   - resolver is nil and an image needs a lookup, with ErrCodeInternal,
//   - rendered cannot be read, with ErrCodeInvalidRequest,
//   - an image in items is not a valid reference, with
//     ErrCodeInvalidRequest,
//   - bom.GateOn cannot read the enabledBy of an item whose image the render
//     shows by tag, with ErrCodeInvalidRequest, or
//   - resolver returns a result count other than the references it was
//     given, or a result for another reference, with ErrCodeInternal.
//
// Errors and reasons quote no value of values, and no content of rendered
// other than image references, since both can hold secrets.
func planImagePins(ctx context.Context, component string, items []bom.PinnableImage, values map[string]any,
	rendered []byte, resolver imageDigestResolver) (*imagePinPlan, error) {

	scope := fmt.Sprintf("plan image pins for component %q", component)
	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, scope)
	}
	listed, err := indexItems(scope, items)
	if err != nil {
		return nil, err
	}
	set, err := bom.ExtractImageSetFromYAML(rendered)
	if err != nil {
		// The cause is not wrapped, since a YAML, descriptor or alias error
		// can quote content of the render.
		reason := "it is not valid YAML"
		switch {
		case bom.IsInvalidStructuredImageDescriptor(err):
			reason = "an image descriptor in it has a malformed member"
		case bom.IsYAMLAliasCycle(err):
			reason = "a YAML alias in it refers to a node that contains it"
		case bom.IsYAMLAliasLimitExceeded(err):
			reason = fmt.Sprintf("its YAML aliases lead to more than %d nodes", defaults.ImageWalkAliasNodeLimit)
		}
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s: read the images of the rendered chart: %s", scope, reason))
	}
	plan, toPin, err := classifyRenderedImages(scope, set.Images, items, values, listed)
	if err != nil {
		return nil, err
	}
	if err := resolvePins(ctx, scope, items, toPin, resolver, plan); err != nil {
		return nil, err
	}
	slices.SortStableFunc(plan.Unpinned, func(a, b unpinnedImage) int { return cmp.Compare(a.Reference, b.Reference) })
	return plan, nil
}

// classifyRenderedImages divides images, which must be sorted, between the
// unpinned images of plan and the items to pin, keyed by item index. It
// returns the error of bom.GateOn for an item whose image it reads by tag.
func classifyRenderedImages(scope string, images []string, items []bom.PinnableImage, values map[string]any,
	listed itemIndex) (plan *imagePinPlan, toPin map[int]pendingPin, err error) {

	plan = &imagePinPlan{}
	toPin = map[int]pendingPin{}
	forms := renderedForms{}
	seen := map[string]bool{}
	for _, raw := range images {
		ref, parseErr := bom.ParseNormalizedImageRef(raw)
		if parseErr != nil {
			plan.Unpinned = append(plan.Unpinned, unpinnedImage{Reference: raw, Kind: unpinnedInvalidReference,
				Reason: fmt.Sprintf("not a valid image reference: %v", stderrors.Unwrap(parseErr))})
			continue
		}
		forms.add(ref, raw)
		if ref.Digest != "" {
			continue
		}
		// images is sorted, so the first spelling of an image is kept.
		if seen[ref.Normalized] {
			continue
		}
		seen[ref.Normalized] = true
		var used []int
		var off []string // the gates of the other items
		for _, i := range listed.byImage[ref.Normalized] {
			on, gateErr := bom.GateOn(items[i].EnabledBy, values)
			if gateErr != nil {
				return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("%s: rendered image %q", scope, items[i].Image), gateErr)
			}
			if on {
				used = append(used, i)
			} else {
				off = append(off, *items[i].EnabledBy)
			}
		}
		if len(used) == 0 {
			plan.Unpinned = append(plan.Unpinned, unpinnedImage{Reference: raw, Kind: unpinnedNotListed,
				Reason: listed.notListedReason(ref, off)})
		}
		var blockers []string
		for _, i := range used {
			url := items[i].BlockedBy
			if url == nil {
				toPin[i] = pendingPin{raw: raw, severalPaths: len(used) > 1 || len(items[i].Pins) > 1}
				continue
			}
			if !slices.Contains(blockers, *url) {
				blockers = append(blockers, *url)
				plan.Unpinned = append(plan.Unpinned, unpinnedImage{Reference: raw, Kind: unpinnedBlockedUpstream,
					Reason: "pinning it is blocked upstream, see " + *url, BlockedBy: *url})
			}
		}
	}
	for i, p := range toPin {
		if p.severalPaths {
			p.otherForms = forms.other(listed.names[i])
			toPin[i] = p
		}
	}
	return plan, toPin, nil
}

// pendingPin is an item to pin, with the reference the render spells it with.
// severalPaths is whether its image can render from several values paths, and
// otherForms then holds the other references the render shows for its
// repository.
type pendingPin struct {
	raw          string
	severalPaths bool
	otherForms   []string
}

// renderedForms holds, for each normalized repository, the references the
// render shows for it.
type renderedForms map[string][]renderedForm

// renderedForm is a reference the render shows, normalized and as spelled.
type renderedForm struct {
	normalized, raw string
}

func (f renderedForms) add(ref bom.NormalizedImageRef, raw string) {
	f[ref.Name] = append(f[ref.Name], renderedForm{normalized: ref.Normalized, raw: raw})
}

// other returns the references the render shows for the repository of ref,
// a tagged reference, other than ref itself, as spelled and in the order they
// were added.
func (f renderedForms) other(ref bom.NormalizedImageRef) []string {
	var out []string
	for _, form := range f[ref.Name] {
		if form.normalized != ref.Normalized {
			out = append(out, form.raw)
		}
	}
	return out
}

// resolvePins looks up the digests of the items toPin names, in a single
// resolver call, and adds each to plan.Pins in item order, or its image once
// to plan.Unpinned when the lookup fails. It returns an error when ctx ends or
// the resolver's results do not match the references it was given.
func resolvePins(ctx context.Context, scope string, items []bom.PinnableImage, toPin map[int]pendingPin,
	resolver imageDigestResolver, plan *imagePinPlan) error {

	if len(toPin) == 0 {
		return nil
	}
	if resolver == nil {
		return errors.New(errors.ErrCodeInternal, scope+": no digest resolver to look up the images to pin")
	}
	order := make([]int, 0, len(toPin))
	refs := make([]string, 0, len(toPin))
	for i := range items {
		if _, ok := toPin[i]; ok {
			order = append(order, i)
			refs = append(refs, items[i].Image)
		}
	}
	results := resolver.ResolveAll(ctx, refs)
	// A lookup cut short by ctx reports the context error as its own, which
	// would read as a registry failure.
	if err := ctx.Err(); err != nil {
		return errors.WrapCtxErr(err, errors.ErrCodeTimeout, scope)
	}
	if len(results) != len(refs) {
		return errors.New(errors.ErrCodeInternal, fmt.Sprintf("%s: the resolver returned %d results for %d images",
			scope, len(results), len(refs)))
	}
	failed := map[string]bool{} // by the reference the render shows
	for k, i := range order {
		r := results[k]
		if r.Reference != refs[k] {
			return errors.New(errors.ErrCodeInternal, fmt.Sprintf("%s: the resolver returned result %d for %q, not %q",
				scope, k+1, r.Reference, refs[k]))
		}
		lookupErr := r.Err
		if lookupErr == nil {
			if reason := digestProblem(items[i], r.Digest); reason != "" {
				code := errors.ErrCodeInvalidRequest
				if !digestform.IsAccepted(r.Digest) {
					code = errors.ErrCodeInternal
				}
				lookupErr = errors.New(code,
					fmt.Sprintf("the resolver returned an unusable digest for %s: %s", items[i].Image, reason))
			}
		}
		if lookupErr != nil {
			if raw := toPin[i].raw; !failed[raw] {
				failed[raw] = true
				plan.Unpinned = append(plan.Unpinned, unpinnedImage{Reference: raw, Kind: unpinnedLookupFailed,
					Reason: "its digest lookup failed: " + lookupErr.Error(), Err: lookupErr})
			}
			continue
		}
		plan.Pins = append(plan.Pins, plannedPin{Item: items[i], Digest: r.Digest, OtherForms: toPin[i].otherForms})
	}
	return nil
}

// itemIndex indexes items by normalized image.
type itemIndex struct {
	// names holds the normalized image of each item, by item index.
	names []bom.NormalizedImageRef
	// byImage maps each normalized image to the indexes of its items.
	byImage map[string][]int
	// tagsByName holds the listed tags of each normalized repository.
	tagsByName map[string][]string
}

// indexItems indexes items. An item with neither a tag nor a digest
// matches no rendered image. It returns an ErrCodeInvalidRequest error when
// the image of an item is not a valid reference.
func indexItems(scope string, items []bom.PinnableImage) (itemIndex, error) {
	idx := itemIndex{names: make([]bom.NormalizedImageRef, len(items)), byImage: map[string][]int{},
		tagsByName: map[string][]string{}}
	for i, item := range items {
		ref, err := bom.ParseNormalizedImageRef(item.Image)
		if err != nil {
			return idx, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("%s: rendered image %q is not a valid image reference: %v", scope, item.Image,
					stderrors.Unwrap(err)))
		}
		idx.names[i] = ref
		if ref.LatestAdded {
			continue
		}
		idx.byImage[ref.Normalized] = append(idx.byImage[ref.Normalized], i)
		if ref.Tag != "" {
			idx.tagsByName[ref.Name] = append(idx.tagsByName[ref.Name], ref.Tag)
		}
	}
	return idx, nil
}

// notListedReason says why the plan uses no item for ref, which must be
// tagged. off holds the enabledBy of each item that names ref. When it is
// empty, the reason says which tags the list names its repository at, if any.
func (idx itemIndex) notListedReason(ref bom.NormalizedImageRef, off []string) string {
	if len(off) > 0 {
		return fmt.Sprintf("the rendered list names it only with enabledBy %s, which the values do not turn on",
			strings.Join(off, ", "))
	}
	tags := idx.tagsByName[ref.Name]
	if len(tags) == 0 {
		return "the rendered list names no item for it"
	}
	return fmt.Sprintf("the rendered list names its repository only at %s, not at %s",
		strings.Join(slices.Compact(slices.Sorted(slices.Values(tags))), ", "), ref.Tag)
}
