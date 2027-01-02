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

package catalogindex

import (
	stderrors "errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/distribution/reference"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/netutil"
)

// maxNameLength and namePattern repeat the catalog name grammar of pkg/recipe,
// which is too heavy to import for it.
const maxNameLength = 63

// reservedCatalog names the embedded catalog, whose evidence is not indexed.
const reservedCatalog = "nvidia"

const ociScheme = "oci://"

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// entryKey is what may appear only once in an index.
type entryKey struct {
	recipeDigest, catalog, bundleDigest string
}

func (e *Entry) key() entryKey {
	return entryKey{e.RecipeDigest, e.Catalog, e.Bundle.Digest}
}

// Add validates e and appends it. An entry with the same recipe digest, catalog
// and bundle digest as one already listed is ErrCodeConflict; any other refusal
// is ErrCodeInvalidRequest. A refused entry leaves the index unchanged.
func (x *Index) Add(e Entry) error {
	path := fmt.Sprintf("spec.entries[%d]", len(x.Spec.Entries))
	if err := e.check(path); err != nil {
		return errors.New(errors.ErrCodeInvalidRequest, err.Error())
	}
	for i := range x.Spec.Entries {
		if x.Spec.Entries[i].key() == e.key() {
			return errors.New(errors.ErrCodeConflict, fmt.Sprintf(
				"%s.bundle.digest: %s is already listed for this recipe and catalog at spec.entries[%d]",
				path, e.Bundle.Digest, i))
		}
	}
	x.Spec.Entries = append(x.Spec.Entries, e)
	return nil
}

// validate checks every rule below the kind and apiVersion. Its errors are
// uncoded, for the caller to name the index in.
func (x *Index) validate() error {
	if err := checkName("metadata.name", x.Metadata.Name); err != nil {
		return err
	}
	seen := make(map[entryKey]int, len(x.Spec.Entries))
	for i := range x.Spec.Entries {
		e := &x.Spec.Entries[i]
		path := fmt.Sprintf("spec.entries[%d]", i)
		if err := e.check(path); err != nil {
			return err
		}
		if prev, ok := seen[e.key()]; ok {
			return refuse(path+".bundle.digest", "repeats spec.entries[%d] for the same recipe and catalog", prev)
		}
		seen[e.key()] = i
	}
	return nil
}

func (e *Entry) check(path string) error {
	if err := checkDigest(path+".recipeDigest", e.RecipeDigest); err != nil {
		return err
	}
	if err := checkName(path+".catalog", e.Catalog); err != nil {
		return err
	}
	if e.Catalog == reservedCatalog {
		return refuse(path+".catalog", "%q is the embedded catalog; use --require-evidence for it", e.Catalog)
	}
	if e.CatalogDigest != "" {
		if err := checkDigest(path+".catalogDigest", e.CatalogDigest); err != nil {
			return err
		}
	}
	if strings.TrimPrefix(e.Bundle.OCI, ociScheme) == "" {
		return refuse(path+".bundle.oci", "is required")
	}
	if _, err := ParseBundleOCI(e.Bundle.OCI); err != nil {
		reason := err.Error()
		if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			reason = se.Message
		}
		return refuse(path+".bundle.oci", "%s", reason)
	}
	return checkDigest(path+".bundle.digest", e.Bundle.Digest)
}

// ParseBundleOCI parses an entry's bundle.oci: an OCI reference with an
// optional "oci://" and tag, and no digest. Every refusal is
// ErrCodeInvalidRequest.
func ParseBundleOCI(ref string) (reference.Named, error) {
	named, err := reference.ParseNormalizedNamed(strings.TrimPrefix(ref, ociScheme))
	if err != nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%q is not an OCI reference, want registry/repository[:tag] with a lowercase repository and no digest",
				netutil.UnlessCredential(ref)))
	}
	// A valid reference holds "@" only before a digest.
	if strings.Contains(ref, "@") {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%q must not carry a digest; set bundle.digest", ref))
	}
	return named, nil
}

func checkName(path, name string) error {
	if len(name) > maxNameLength || !namePattern.MatchString(name) {
		return refuse(path, "%q must be a lowercase DNS label of at most %d characters", name, maxNameLength)
	}
	return nil
}

func checkDigest(path, digest string) error {
	if !digestPattern.MatchString(digest) {
		return refuse(path, "%q must be sha256: and 64 lowercase hex characters", digest)
	}
	return nil
}

// fieldError says which field of an index is refused, and why.
type fieldError struct {
	field, reason string
}

func (e *fieldError) Error() string { return e.field + ": " + e.reason }

func refuse(field, format string, args ...any) error {
	return &fieldError{field: field, reason: fmt.Sprintf(format, args...)}
}
