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
	"fmt"
	"maps"
	"reflect"
	"slices"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/component"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/valuepath"
)

// pinImage pins item.Image to dgst by writing each string of
// item.PinValues(dgst) into values at its dotted path, creating missing
// intermediate maps. item must come from bom.ParseDeclaredImages, which checks
// its image and that its paths are well formed and overlap no other path of
// the same or another item, except where another item of the same image has an
// identical pin, which writes the same value.
// A path that is absent or holds a string, a number, a bool or null is written
// whatever it held. It returns an ErrCodeInvalidRequest error naming the image,
// and leaves values unchanged, when:
//   - values is nil,
//   - the pins of item cannot hold dgst, as digestProblem reports,
//   - item has a blockedBy or no pins,
//   - a pin names no form,
//   - the pins name a path twice, or a path their form does not write, such
//     as a second form or a clearTag beside a reference,
//   - a path holds a map or a list,
//   - an ancestor of a path is a nil map,
//   - two ancestors are the same map, so a write through one changes the
//     other, or
//   - an ancestor of a path exists and is not a map, including an ancestor
//     that another of item's paths writes.
//
// Errors never quote a value from values.
func pinImage(values map[string]any, item bom.PinnableImage, dgst string) error {
	refuse := func(reason string) error {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("pin image %q: %s", item.Image, reason))
	}
	if values == nil {
		return refuse("the values are nil")
	}
	if reason := digestProblem(item, dgst); reason != "" {
		return refuse(reason)
	}
	if item.BlockedBy != nil {
		return refuse("the image is blocked upstream, because no values path can pin it or make bom-docs cannot verify its pin")
	}
	if len(item.Pins) == 0 {
		return refuse("the image lists no pins")
	}
	named := 0
	for i, p := range item.Pins {
		if form, _ := p.Form(); form == "" {
			return refuse(fmt.Sprintf("pin %d names no form", i+1))
		}
		for _, path := range []*string{p.Reference, p.Digest, p.ClearTag, p.SHA256Hex, p.Tag} {
			if path != nil {
				named++
			}
		}
	}

	pins := item.PinValues(dgst)
	// PinValues writes one form per pin and keeps the last value of a path
	// named twice, so a short count means a path left unpinned, or a digest
	// overwritten by a cleared tag.
	if len(pins) != named {
		return refuse("its pins name a path twice, or a path their form does not write")
	}
	overrides := make(map[string]any, len(pins))
	// The trial below runs on a copy, which gives every path its own maps.
	// When two ancestors share one map in values, a write through one changes
	// the other, so the trial would pass and the write could still fail or
	// erase an earlier pin.
	ancestors := map[uintptr]string{reflect.ValueOf(values).Pointer(): ""}
	for _, path := range slices.Sorted(maps.Keys(pins)) {
		// The writer replaces a map or a list at path with the string.
		current, _ := valuepath.Get(values, path)
		if kind := reflect.ValueOf(current).Kind(); kind == reflect.Map || kind == reflect.Slice || kind == reflect.Array {
			return refuse(fmt.Sprintf("path %q holds a map or a list, not a value a pin can replace", path))
		}
		// The writer panics writing into a nil map, and the trial cannot see
		// one, since the copy turns it into an empty map.
		for i := range len(path) {
			if path[i] != '.' {
				continue
			}
			v, _ := valuepath.Get(values, path[:i])
			m, isMap := v.(map[string]any)
			if !isMap {
				continue
			}
			if m == nil {
				return refuse(fmt.Sprintf("path %q runs through a nil map at %q", path, path[:i]))
			}
			ptr := reflect.ValueOf(m).Pointer()
			if other, seen := ancestors[ptr]; seen && other != path[:i] {
				return refuse(fmt.Sprintf("%s and %q are the same map, so a write through one changes the other", ancestorName(other), path[:i]))
			}
			ancestors[ptr] = path[:i]
		}
		overrides[path] = pins[path]
	}
	// The writer refuses a non-map ancestor but writes every other path, so a
	// trial on a copy finds the refusal before values changes.
	if err := component.ApplyTypedOverrides(component.DeepCopyMap(values), overrides); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("pin image %q", item.Image), err)
	}
	if err := component.ApplyTypedOverrides(values, overrides); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("pin image %q", item.Image), err)
	}
	return nil
}

// digestProblem returns why the pins of item cannot hold dgst, or the empty
// string when they can. They cannot when digestform.IsAccepted refuses dgst,
// or when a pin has the sha256Hex form and dgst is not a sha256 digest.
func digestProblem(item bom.PinnableImage, dgst string) string {
	if !digestform.IsAccepted(dgst) {
		return fmt.Sprintf("%q is not a digest AICR accepts, such as sha256:<64 lowercase hex>", dgst)
	}
	for _, p := range item.Pins {
		if p != nil && p.SHA256Hex != nil && !digestform.IsSHA256(dgst) {
			return fmt.Sprintf("path %q takes the hex of a sha256 digest, and %q is not one", *p.SHA256Hex, dgst)
		}
	}
	return ""
}

// ancestorName names an ancestor prefix in an error, calling the empty prefix
// the values root.
func ancestorName(prefix string) string {
	if prefix == "" {
		return "the values root"
	}
	return fmt.Sprintf("%q", prefix)
}
