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

package mirror

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/distribution/reference"

	"aicr.run/pkg/errors"
)

// Coverage is how a MirrorList covers an image a pod requests. The list
// covers it when it names the image in the requested form, mismatches it when
// it names the image only in a form a mirror may not serve as requested, and
// misses it otherwise.
type Coverage string

const (
	CoverageCovered  Coverage = "covered"
	CoverageMismatch Coverage = "mismatch"
	CoverageMissing  Coverage = "missing"
)

// ImageCoverage is how a MirrorList covers one requested image.
type ImageCoverage struct {
	// Image is the requested reference, normalized.
	Image    string
	Coverage Coverage
	// Reason says why a mismatch may not be served. It is empty otherwise.
	Reason string
}

// CompareImages returns how listed, the Images of a MirrorList, cover each
// reference in requested, one entry per normalized reference, sorted by
// Image. A reference with neither a tag nor a digest gets the latest tag, as
// a container runtime does. It returns an ErrCodeInvalidRequest error when a
// listed or requested reference is not an image reference.
func CompareImages(listed, requested []string) ([]ImageCoverage, error) {
	tags := map[string]bool{}            // repository:tag of each image listed without a digest
	digestTags := map[string]bool{}      // repository:tag of each image listed with a digest
	repoDigests := map[string]bool{}     // repository@digest of each image listed with a digest
	digestRepos := map[string][]string{} // repositories each listed digest is under
	for _, ref := range listed {
		img, err := parseImage("mirror list image", ref)
		if err != nil {
			return nil, err
		}
		if img.digest == "" {
			tags[img.tag] = true
			continue
		}
		if img.tag != "" {
			digestTags[img.tag] = true
		}
		repoDigests[img.name+"@"+img.digest] = true
		digestRepos[img.digest] = append(digestRepos[img.digest], img.name)
	}

	byImage := map[string]ImageCoverage{}
	for _, ref := range requested {
		img, err := parseImage("requested image", ref)
		if err != nil {
			return nil, err
		}
		c := ImageCoverage{Image: img.normalized, Coverage: CoverageMissing}
		switch {
		case img.digest != "" && repoDigests[img.name+"@"+img.digest]:
			c.Coverage = CoverageCovered
		case img.digest != "" && img.tag != "" && tags[img.tag]:
			c.Coverage = CoverageMismatch
			c.Reason = "listed by tag only, so the mirror holds the digest the tag had at mirror time"
		case img.digest != "" && len(digestRepos[img.digest]) > 0:
			c.Coverage = CoverageMismatch
			c.Reason = "digest listed only under " +
				strings.Join(slices.Compact(slices.Sorted(slices.Values(digestRepos[img.digest]))), ", ")
		case img.digest == "" && tags[img.tag]:
			c.Coverage = CoverageCovered
		case img.digest == "" && digestTags[img.tag]:
			c.Coverage = CoverageMismatch
			c.Reason = "listed with a digest, so whether the mirror serves the tag depends on the mirror tool"
		}
		byImage[c.Image] = c
	}
	return slices.SortedFunc(maps.Values(byImage), func(a, b ImageCoverage) int {
		return strings.Compare(a.Image, b.Image)
	}), nil
}

// image is the parts of a normalized image reference CompareImages keys on.
type image struct {
	normalized string
	name       string // repository
	tag        string // repository:tag, or "" when the reference has no tag
	digest     string // "" when the reference has no digest
}

// parseImage returns ref normalized and split into its parts. It returns an
// ErrCodeInvalidRequest error naming ref as a what when ref is not an image
// reference.
func parseImage(what, ref string) (image, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return image{}, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s %q", what, ref), err)
	}
	named = reference.TagNameOnly(named)
	img := image{normalized: named.String(), name: named.Name()}
	if t, ok := named.(reference.Tagged); ok {
		img.tag = named.Name() + ":" + t.Tag()
	}
	if d, ok := named.(reference.Digested); ok {
		img.digest = d.Digest().String()
	}
	return img, nil
}
