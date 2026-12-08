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

package main

import (
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
)

// readDeclaredImages returns the launched images of the entry that
// bom.DeclaredImages.ChartFor selects in c's images.yaml for c's registry
// repository, chart and version, or nil when c has no images.yaml. It returns
// an ErrCodeInvalidRequest error when the file is invalid, when no entry or
// several entries apply, or when c deploys no Helm chart, and an
// ErrCodeInternal error when the recipes directory cannot be opened.
func readDeclaredImages(repoRoot string, c component, version string) ([]bom.DeclaredImage, error) {
	root, err := os.OpenRoot(filepath.Join(repoRoot, "recipes"))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "open recipes root", err)
	}
	defer root.Close() // read-only handle
	data, err := readBoundedFile(root, path.Join("components", c.Name, bom.DeclaredImagesFile))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := bom.ParseDeclaredImages(c.Name, data)
	if err != nil {
		return nil, err
	}
	if c.kind() != kindHelm {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q declares images in %s but deploys no Helm chart", c.Name, bom.DeclaredImagesFile),
			map[string]any{componentContextKey: c.Name})
	}
	entry, err := d.ChartFor(c.Helm.DefaultRepository, c.effectiveChart(), version)
	if err != nil {
		return nil, err
	}
	return entry.Launched, nil
}
