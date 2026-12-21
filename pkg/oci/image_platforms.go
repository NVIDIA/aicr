// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package oci

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	apperrors "aicr.run/pkg/errors"
)

// ImagePlatform is one platform an image is published for.
type ImagePlatform struct {
	// Platform is os/architecture, with /variant when the image names one,
	// such as linux/arm64/v8.
	Platform string `json:"platform" yaml:"platform"`
	// Digest is the digest of that platform's image manifest.
	Digest string `json:"digest" yaml:"digest"`
}

// Platforms returns the platforms of the manifest that ref pins by digest,
// sorted by Platform. For an image index that is each image manifest it
// lists, other than an attestation manifest, which names no platform. For a
// single image it is the platform its config names, at ref's digest.
//
// ref must carry a sha256 digest, so the answer cannot move: resolve a tag
// with Resolve first. A tag beside the digest is ignored. The request is
// authenticated and bounded as Resolve's is, and the error carries one of the
// codes Resolve documents, with ErrCodeInvalidRequest also for a ref without
// a digest.
func (r *ImageResolver) Platforms(ctx context.Context, ref string) ([]ImagePlatform, error) {
	named, err := parseImageReference(ref)
	if err != nil {
		return nil, err
	}
	digested, ok := named.(reference.Digested)
	if !ok {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("image reference %q carries no digest; resolve its tag first", ref))
	}
	key := named.String()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, apperrors.WrapCtxErr(ctxErr, apperrors.ErrCodeTimeout, "list platforms of "+key)
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	manifest, err := registryDigest(named, digested, r.plainHTTP)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid image reference %s", key), err)
	}
	puller, err := remote.NewPuller(r.remote...)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInternal, "list platforms of "+key, err)
	}
	desc, err := puller.Get(ctx, manifest)
	if err == nil {
		err = checkManifestBody(desc)
	}
	if err != nil {
		return nil, classifyImageLookupError(ctx, manifest, key, err)
	}
	mediaType, ok := imageManifestMediaType(desc.MediaType)
	if !ok {
		return nil, apperrors.New(apperrors.ErrCodeUnavailable, fmt.Sprintf(
			"list platforms of %s: registry answered with a content type that is not an image manifest or index", key))
	}

	var out []ImagePlatform
	if mediaType.IsIndex() {
		out, err = indexPlatforms(desc)
	} else {
		out, err = imagePlatform(desc)
	}
	if err != nil {
		return nil, classifyImageLookupError(ctx, manifest, key, err)
	}
	slices.SortFunc(out, func(a, b ImagePlatform) int {
		return strings.Compare(a.Platform+" "+a.Digest, b.Platform+" "+b.Digest)
	})
	return out, nil
}

func indexPlatforms(desc *remote.Descriptor) ([]ImagePlatform, error) {
	index, err := desc.ImageIndex()
	if err != nil {
		return nil, err
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	var out []ImagePlatform
	for _, m := range manifest.Manifests {
		if !m.MediaType.IsImage() || m.Platform == nil || m.Platform.OS == "unknown" || m.Platform.Architecture == "unknown" {
			continue
		}
		out = append(out, ImagePlatform{Platform: platformString(*m.Platform), Digest: m.Digest.String()})
	}
	return out, nil
}

func imagePlatform(desc *remote.Descriptor) ([]ImagePlatform, error) {
	image, err := desc.Image()
	if err != nil {
		return nil, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, err
	}
	platform := config.Platform()
	if platform == nil {
		return nil, apperrors.New(apperrors.ErrCodeUnavailable, "image config names no platform")
	}
	return []ImagePlatform{{Platform: platformString(*platform), Digest: desc.Digest.String()}}, nil
}

func platformString(p v1.Platform) string {
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

// registryDigest returns the go-containerregistry digest reference for named,
// marked insecure when plainHTTP lists its registry, as registryTag does.
func registryDigest(named reference.Named, digested reference.Digested, plainHTTP []string) (name.Digest, error) {
	domain := reference.Domain(named)
	registry, err := name.NewRegistry(domain)
	if err == nil && slices.Contains(plainHTTP, registry.RegistryStr()) {
		registry, err = name.NewRegistry(domain, name.Insecure)
	}
	if err != nil {
		return name.Digest{}, err
	}
	return registry.Repo(reference.Path(named)).Digest(digested.Digest().String()), nil
}
