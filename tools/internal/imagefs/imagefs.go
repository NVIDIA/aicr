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

// Package imagefs reads the filesystem of a container image from its registry.
package imagefs

import (
	"context"
	"io"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"aicr.run/pkg/errors"
)

const (
	readTimeout     = 10 * time.Minute
	imageContextKey = "image"
)

// Read calls read with the flattened filesystem of the linux/amd64 variant of
// image, as a tar stream, and returns its result. The fetch and read together
// are bounded by a timeout. A malformed reference is an ErrCodeInvalidRequest
// error, and a failed fetch, or a layer that fails after read returns, an
// ErrCodeUnavailable one. An error from read, including a layer failure read
// sees, is returned unchanged.
func Read[T any](ctx context.Context, image string, read func(io.Reader) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()

	var zero T
	errCtx := map[string]any{imageContextKey: image}
	ref, err := name.ParseReference(image)
	if err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse image reference", err, errCtx)
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeUnavailable, "fetch image", err, errCtx)
	}
	rc := mutate.Extract(img)
	defer rc.Close() // read-only stream
	out, err := read(rc)
	if err != nil {
		return zero, err
	}
	// Extract ends the tar stream before it reports a failed layer, so a
	// reader that stops at the tar footer sees only the layers before it.
	if _, err = io.Copy(io.Discard, rc); err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeUnavailable, "extract image", err, errCtx)
	}
	return out, nil
}
