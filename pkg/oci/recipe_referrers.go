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
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"

	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
)

// Annotations returns a copy of the staged manifest's annotations. They are
// covered by the manifest digest, so a signature over that digest covers them
// too.
func (a *StagedRecipeArtifact) Annotations() map[string]string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.manifest.Annotations)
}

// ReferrerLayers returns the content of every OCI 1.1 referrer of the staged
// manifest whose artifact type is artifactType, in referrer digest order. A
// referrer must be an image manifest of that artifact type with the staged
// manifest as its subject and exactly one layer of that type, as PushReferrer
// writes it. Anything else is an ErrCodeInvalidRequest error rather than
// skipped, so a malformed signature can never pass for an absent one. Every
// manifest and layer is read within maxBytes and checked against its digest.
// More than defaults.MaxOCIRecipeReferrers referrers, or more than
// defaults.MaxOCIRecipeReferrerBytes of their manifests and layers together,
// is ErrCodeInvalidRequest, refused before the content past the cap is read.
func (a *StagedRecipeArtifact) ReferrerLayers(ctx context.Context, artifactType string, maxBytes int64) ([][]byte, error) {
	if a == nil {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest, "staged OCI recipe artifact is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.remote == nil {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest, "staged OCI recipe artifact is closed")
	}
	ctx, cancel := context.WithTimeout(ctx, defaults.OCIRecipePullTimeout)
	defer cancel()

	var (
		referrers []ociv1.Descriptor
		overCount error
	)
	err := a.remote.Referrers(ctx, a.descriptor, artifactType, func(page []ociv1.Descriptor) error {
		if len(page) > a.referrerLimits.maxCount-len(referrers) {
			overCount = apperrors.New(apperrors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s has more than %d referrers of type %s", a.reference, a.referrerLimits.maxCount, artifactType))
			return overCount
		}
		referrers = append(referrers, page...)
		return nil
	})
	if overCount != nil {
		return nil, overCount
	}
	if err != nil {
		return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeUnavailable,
			"list referrers of "+a.reference)
	}
	slices.SortFunc(referrers, func(x, y ociv1.Descriptor) int {
		return strings.Compare(x.Digest.String(), y.Digest.String())
	})

	out := make([][]byte, 0, len(referrers))
	var read int64
	for _, ref := range referrers {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, apperrors.WrapCtxErr(ctxErr, apperrors.ErrCodeTimeout, "read referrers of "+a.reference)
		}
		if chargeErr := a.chargeReferrerRead(&read, ref); chargeErr != nil {
			return nil, chargeErr
		}
		data, readErr := a.readVerified(ctx, ref, maxBytes, "referrer manifest")
		if readErr != nil {
			return nil, readErr
		}
		var manifest ociv1.Manifest
		if err = json.Unmarshal(data, &manifest); err != nil {
			return nil, apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
				fmt.Sprintf("referrer %s is not an image manifest", ref.Digest), err)
		}
		if problem := referrerProblem(manifest, artifactType, a.descriptor); problem != "" {
			return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
				fmt.Sprintf("referrer %s of %s %s", ref.Digest, a.reference, problem))
		}
		if chargeErr := a.chargeReferrerRead(&read, manifest.Layers[0]); chargeErr != nil {
			return nil, chargeErr
		}
		layer, readErr := a.readVerified(ctx, manifest.Layers[0], maxBytes, "referrer layer")
		if readErr != nil {
			return nil, readErr
		}
		out = append(out, layer)
	}
	return out, nil
}

// chargeReferrerRead adds desc's declared size to read, the referrer bytes
// read so far, or refuses it when that would pass the cap. readVerified then
// holds the content to the declared size.
func (a *StagedRecipeArtifact) chargeReferrerRead(read *int64, desc ociv1.Descriptor) error {
	if desc.Size > a.referrerLimits.maxBytes-*read {
		return apperrors.New(apperrors.ErrCodeInvalidRequest, fmt.Sprintf(
			"referrers of %s are over the %d-byte total cap", a.reference, a.referrerLimits.maxBytes))
	}
	*read += desc.Size
	return nil
}

// referrerProblem says how manifest differs from the referrer PushReferrer
// writes for subject, or returns empty when it does not.
func referrerProblem(manifest ociv1.Manifest, artifactType string, subject ociv1.Descriptor) string {
	switch {
	case manifest.MediaType != ociv1.MediaTypeImageManifest:
		return "is not an OCI image manifest"
	case manifest.ArtifactType != artifactType:
		return fmt.Sprintf("has artifact type %q, not %q", manifest.ArtifactType, artifactType)
	case manifest.Subject == nil || manifest.Subject.Digest != subject.Digest:
		return "does not name the staged manifest as its subject"
	case len(manifest.Layers) != 1:
		return fmt.Sprintf("has %d layers, not 1", len(manifest.Layers))
	case manifest.Layers[0].MediaType != artifactType:
		return fmt.Sprintf("has a layer of type %q, not %q", manifest.Layers[0].MediaType, artifactType)
	}
	return ""
}

// readVerified fetches desc's content, refusing it before the read when its
// declared size is over maxBytes, and checks the bytes against its size and
// digest. Only content that fails those checks is ErrCodeInvalidRequest; a
// read that breaks off is ErrCodeUnavailable, or the context's code.
func (a *StagedRecipeArtifact) readVerified(ctx context.Context, desc ociv1.Descriptor, maxBytes int64,
	what string) ([]byte, error) {

	if desc.Size < 0 || desc.Size > maxBytes {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s %s is %d bytes, over the %d-byte cap", what, desc.Digest, desc.Size, maxBytes))
	}
	rc, err := a.remote.Fetch(ctx, desc)
	if err != nil {
		return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeUnavailable,
			fmt.Sprintf("fetch %s %s", what, desc.Digest))
	}
	defer func() { _ = rc.Close() }()
	data, err := content.ReadAll(rc, desc)
	switch {
	case stderrors.Is(err, content.ErrMismatchedDigest), stderrors.Is(err, content.ErrTrailingData),
		stderrors.Is(err, content.ErrInvalidDescriptorSize):
		return nil, apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s %s does not match its descriptor", what, desc.Digest), err)
	case err != nil:
		return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeUnavailable,
			fmt.Sprintf("read %s %s", what, desc.Digest))
	}
	return data, nil
}
