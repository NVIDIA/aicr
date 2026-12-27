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
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/serializer"
)

// newFileMode is the mode of an index Write creates. An index holds no secret.
const newFileMode fs.FileMode = 0o644

// Write replaces the file at path with the index, its entries sorted by
// recipeDigest, catalog and bundle.digest, so equal indexes give equal bytes.
// An index that Load would refuse is ErrCodeInvalidRequest. The file is renamed
// into place, keeping the mode of the file it replaces, and any failure leaves
// that file as it was.
func (x *Index) Write(ctx context.Context, path string) error {
	data, err := x.marshal(path)
	if err != nil {
		return err
	}
	// Checked here rather than behind a boundedio.Do boundary, which would
	// abandon a write that could still rename after the caller saw a failure.
	if ctx.Err() != nil {
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "write evidence index "+path)
	}
	return replaceFile(path, data)
}

// marshal validates x and encodes it. It leaves the order of x's entries alone.
func (x *Index) marshal(path string) ([]byte, error) {
	if !header.IsSupportedEvidenceIndex(x.Kind, x.APIVersion) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence index %s: unsupported kind %q, apiVersion %q", path, x.Kind, x.APIVersion))
	}
	if err := x.validate(); err != nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("evidence index %s: %s", path, err))
	}
	sorted := *x
	sorted.Spec.Entries = slices.Clone(x.Spec.Entries)
	slices.SortFunc(sorted.Spec.Entries, func(a, b Entry) int {
		return cmp.Or(
			cmp.Compare(a.RecipeDigest, b.RecipeDigest),
			cmp.Compare(a.Catalog, b.Catalog),
			cmp.Compare(a.Bundle.Digest, b.Bundle.Digest),
		)
	})
	data, err := serializer.MarshalYAMLDeterministic(sorted)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "encode evidence index "+path)
	}
	if err = checkSize(path, data); err != nil {
		return nil, err
	}
	return data, nil
}

// replaceFile writes data to a temp file beside path and renames it onto path.
func replaceFile(path string, data []byte) (err error) {
	mode := newFileMode
	switch info, statErr := os.Stat(path); {
	case statErr == nil:
		mode = info.Mode().Perm()
	case !stderrors.Is(statErr, fs.ErrNotExist):
		return errors.Wrap(errors.ErrCodeInternal, "inspect evidence index "+path, statErr)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".evidence-index-*.tmp")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create temp file for evidence index "+path, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()

	_, writeErr := tmp.Write(data)
	chmodErr := tmp.Chmod(mode)
	// Closing a writable handle can report a buffered write failure.
	closeErr := tmp.Close()
	if failed := stderrors.Join(writeErr, chmodErr, closeErr); failed != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write temp file for evidence index "+path, failed)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "rename evidence index into place at "+path, err)
	}
	return nil
}
