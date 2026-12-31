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
	"fmt"
	"path"

	"github.com/distribution/reference"

	"aicr.run/pkg/errors"
)

// NormalizedImageRef is an image reference normalized by Docker's rules. A
// name with no registry is a Docker Hub name, and a reference with neither a
// tag nor a digest gets latest, so "nginx" has the Normalized form
// "docker.io/library/nginx:latest".
type NormalizedImageRef struct {
	// Normalized is the whole reference, e.g. "docker.io/library/nginx:latest".
	Normalized string
	// Name is the repository with its registry host, e.g.
	// "docker.io/library/nginx".
	Name string
	// Tag is the tag without its colon. It is empty when the reference has a
	// digest and no tag.
	Tag string
	// Digest is the digest without its @, e.g. "sha256:...". It is empty when
	// the reference has none.
	Digest string
	// LatestAdded reports whether the reference had neither a tag nor a
	// digest, so Tag is the latest it was given.
	LatestAdded bool
}

// ParseNormalizedImageRef parses ref and returns it normalized. Unlike
// ParseImageRef, it adds latest to a reference with neither a tag nor a
// digest, and it returns an ErrCodeInvalidRequest error when ref is not an
// image reference. The error's message is ref quoted, and its cause is the
// parse error of github.com/distribution/reference.
func ParseNormalizedImageRef(ref string) (NormalizedImageRef, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return NormalizedImageRef{}, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("%q", ref), err)
	}
	n := NormalizedImageRef{LatestAdded: reference.IsNameOnly(named)}
	named = reference.TagNameOnly(named)
	n.Normalized, n.Name = named.String(), named.Name()
	if t, ok := named.(reference.Tagged); ok {
		n.Tag = t.Tag()
	}
	if d, ok := named.(reference.Digested); ok {
		n.Digest = d.Digest().String()
	}
	return n, nil
}

// SameBuild reports whether r and other count as the same build of an image.
// When both have a digest, the digests alone decide. Otherwise only their tags
// and the last path segments of their names are compared. A copy at another
// registry or path then matches, and so does an unrelated image with the same
// last segment and tag, so true is not proof of the same build.
func (r NormalizedImageRef) SameBuild(other NormalizedImageRef) bool {
	if r.Digest != "" && other.Digest != "" {
		return r.Digest == other.Digest
	}
	return r.Tag == other.Tag && path.Base(r.Name) == path.Base(other.Name)
}
