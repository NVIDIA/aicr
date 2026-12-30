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

package recipe

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"strings"

	"aicr.run/pkg/errors"
)

// FileLayers is one component file as each layer of a catalog holds it. A nil
// field means that layer has no such file.
type FileLayers struct {
	Base     []byte
	External []byte
}

// fileLayersReader is a provider that wraps another one and reads the layers
// of a file from it.
type fileLayersReader interface {
	ReadFileLayers(ctx context.Context, name string) (FileLayers, error)
}

// ReadFileLayers returns the copies dp holds of name, the slash-separated path
// of a file under components/. A nil dp reads the embedded catalog. The layers
// are:
//   - Base, for a file only the built-in catalog ships.
//   - External, for a file only a --data directory, an OCI catalog or another
//     catalog of a composition ships.
//   - Both, for a file a --data directory or an OCI catalog ships over one that
//     the catalog under it serves. Base is then the copy that catalog serves,
//     which can be a partner's.
//
// A file in no layer gives a zero FileLayers and no error, and an empty file
// gives a non-nil slice. The caller owns the returned bytes. An
// ArtifactProvider gives the files as they were before its artifact bindings
// were applied.
//
// Any other DataProvider gives the one copy its ReadFile returns, which is
// External when its Source is CatalogSourceExternal and Base otherwise. One
// that wraps another provider gives both copies only when it has a
// ReadFileLayers(ctx, name) method.
//
// It returns an ErrCodeInvalidRequest error when name is not a clean path
// under components/, or is a renamed manifest, which a layer can hold under
// either of two paths. A layered or composed provider gives an ErrCodeInternal
// error, which does not match fs.ErrNotExist, for a file it had when it was
// opened and that is gone when it is read.
func ReadFileLayers(ctx context.Context, dp DataProvider, name string) (FileLayers, error) {
	_, renamed := renamedCatalogFile(name)
	if renamed || !fs.ValidPath(name) || !strings.HasPrefix(name, "components/") {
		return FileLayers{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("cannot read the layers of %q, which is not a component file with one path", name))
	}
	if err := ctx.Err(); err != nil {
		return FileLayers{}, errors.WrapCtxErr(err, errors.ErrCodeTimeout,
			fmt.Sprintf("context ended before reading the layers of %q", name))
	}
	if dp == nil {
		dp = defaultEmbeddedProvider
	}
	switch p := dp.(type) {
	case fileLayersReader:
		return p.ReadFileLayers(ctx, name)
	case *ArtifactProvider:
		return FileLayers{Base: bytes.Clone(p.embedded[name]), External: bytes.Clone(p.external[name])}, nil
	case *CatalogSnapshot:
		return FileLayers{Base: bytes.Clone(p.embedded[name]), External: bytes.Clone(p.external[name])}, nil
	case *LayeredDataProvider:
		if p.externalOnly {
			break
		}
		if !p.externalFiles[name] {
			return ReadFileLayers(ctx, p.embedded, name)
		}
		external, err := p.ReadExternalFile(ctx, name)
		if err != nil {
			return FileLayers{}, readError(name, err)
		}
		base, err := readLayer(ctx, p.embedded, name)
		if err != nil {
			return FileLayers{}, err
		}
		return FileLayers{Base: base, External: external}, nil
	}
	data, err := readLayer(ctx, dp, name)
	if err != nil {
		return FileLayers{}, err
	}
	if dp.Source(name) == sourceExternal {
		return FileLayers{External: data}, nil
	}
	return FileLayers{Base: data}, nil
}

// readLayer returns the content of name in dp, or nil when dp has no such file.
// It returns an error when dp had the file and it is gone.
func readLayer(ctx context.Context, dp DataProvider, name string) ([]byte, error) {
	data, err := GetManifestContentWithContext(ctx, dp, name)
	switch {
	case err == nil:
		// A provider may return nil for an empty file.
		return append([]byte{}, data...), nil
	case isNotFoundReadError(err) && !indexesFile(dp, name):
		return nil, nil
	default:
		return nil, readError(name, err)
	}
}

// readError returns the error of a failed read of name, which is err unless the
// file is gone. The error for a gone file does not wrap err, so that no caller
// takes it for a file the catalog never had.
func readError(name string, err error) error {
	if !isNotFoundReadError(err) {
		return err
	}
	return errors.New(errors.ErrCodeInternal,
		fmt.Sprintf("file %q is gone since the catalog was opened: %v", name, err))
}

// indexesFile reports whether a layer or a composition in dp had name when it
// was opened.
func indexesFile(dp DataProvider, name string) bool {
	switch p := dp.(type) {
	case *LayeredDataProvider:
		return p.externalFiles[name] || indexesFile(p.embedded, name)
	case *ComposedDataProvider:
		return p.CatalogOf(name) != ""
	}
	return false
}
