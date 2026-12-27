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
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/internal/boundedio"
	"aicr.run/pkg/internal/strictdoc"
)

// errNotOneDocument words strictdoc.ErrNotOneDocument for an index.
var errNotOneDocument = stderrors.New("an index must be one document")

// Load reads the index file at path, as Read does. A file that cannot be opened
// is ErrCodeInvalidRequest and wraps the cause, so a caller can test for
// fs.ErrNotExist. A file read that outlasts ctx, or defaults.FileReadTimeout,
// is ErrCodeTimeout, or ErrCodeCanceled when ctx was canceled.
func Load(ctx context.Context, path string) (*Index, error) {
	var data []byte
	// Not boundedio.ReadFile, which refuses symlinks: a mounted ConfigMap is one.
	if err := boundedio.Do(ctx, "evidence index "+path, func() error {
		f, err := os.Open(path)
		if err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "open evidence index "+path, err)
		}
		defer func() { _ = f.Close() }()
		data, err = readDocument(path, f)
		return err
	}); err != nil {
		return nil, err
	}
	return parse(path, data)
}

// Read reads one EvidenceIndex document, JSON or YAML. name labels it in errors.
// It reads at most defaults.MaxEvidenceIndexBytes and checks the document's
// kind and apiVersion before decoding the rest (ADR-022 §8). Keys must be
// spelled exactly and appear once per object. Every refusal is
// ErrCodeInvalidRequest.
func Read(ctx context.Context, name string, r io.Reader) (*Index, error) {
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read evidence index "+name)
	}
	data, err := readDocument(name, r)
	if err != nil {
		return nil, err
	}
	return parse(name, data)
}

// readDocument reads at most one byte past defaults.MaxEvidenceIndexBytes, so
// parse can tell an oversized index from one at the cap.
func readDocument(name string, r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, defaults.MaxEvidenceIndexBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "read evidence index "+name, err)
	}
	return data, nil
}

func checkSize(name string, data []byte) error {
	if int64(len(data)) > defaults.MaxEvidenceIndexBytes {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence index %s exceeds %d bytes", name, defaults.MaxEvidenceIndexBytes))
	}
	return nil
}

func parse(name string, data []byte) (*Index, error) {
	if err := checkSize(name, data); err != nil {
		return nil, err
	}
	var head struct {
		APIVersion string `json:"apiVersion" yaml:"apiVersion"`
		Kind       string `json:"kind" yaml:"kind"`
	}
	if err := strictdoc.DecodeLenient(data, &head); err != nil {
		if stderrors.Is(err, strictdoc.ErrNotOneDocument) {
			err = errNotOneDocument
		}
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode evidence index "+name, err)
	}
	if !header.IsSupportedEvidenceIndex(head.Kind, head.APIVersion) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unsupported evidence index %s: kind %q (want %q), apiVersion %q (want %q)%s",
			name, head.Kind, Kind, head.APIVersion, APIVersion, header.RetirementNote(head.APIVersion)))
	}

	var x Index
	if err := strictdoc.Decode(data, &x); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode evidence index "+name, err)
	}
	if err := x.validate(); err != nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("evidence index %s: %s", name, err))
	}
	return &x, nil
}
