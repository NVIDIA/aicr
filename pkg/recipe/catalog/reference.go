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

package catalog

import (
	"fmt"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/netutil"
	"aicr.run/pkg/oci"
)

// CanonicalRepository returns the canonical "registry/repository" of
// repository, which may carry the oci:// scheme and be in short form, as
// ArtifactOptions.Repository and catalog rules expect it.
func CanonicalRepository(repository string) (string, error) {
	named, err := reference.ParseNormalizedNamed(oci.TrimScheme(repository))
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid OCI catalog repository %q, want registry/repository with a lowercase repository",
				netutil.UnlessCredential(repository)), netutil.CauseUnlessCredential(repository, err))
	}
	return named.Name(), nil
}

// ParsePinnedReference splits ref, "registry/repository@sha256:<hex>" with an
// optional oci:// scheme, into its canonical repository and the digest that
// selects the artifact. A tag, alone or beside the digest, is refused.
func ParsePinnedReference(ref string) (repository, selector string, err error) {
	target := oci.TrimScheme(ref)
	_, pinned, ok := strings.Cut(target, "@")
	if !ok {
		return "", "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog reference %q must pin a digest: registry/repository@sha256:<hex>", netutil.UnlessCredential(ref)))
	}
	manifest, err := digest.Parse(pinned)
	if err != nil || manifest.Algorithm() != digest.SHA256 {
		return "", "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog reference %q must pin a sha256 digest: registry/repository@sha256:<64 lowercase hex>",
			netutil.UnlessCredential(ref)))
	}
	named, err := reference.ParseNormalizedNamed(target)
	if err != nil {
		return "", "", errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("catalog reference %q is not an OCI reference, want registry/repository@sha256:<hex> with a lowercase repository",
				netutil.UnlessCredential(ref)), netutil.CauseUnlessCredential(ref, err))
	}
	if _, tagged := named.(reference.Tagged); tagged {
		return "", "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog reference %q must pin a digest without a tag: registry/repository@sha256:<hex>", ref))
	}
	return named.Name(), manifest.String(), nil
}
