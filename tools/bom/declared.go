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

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
)

// declaredRequiredComponents names the components whose operators launch
// images that no render of their chart shows. Each must keep an images.yaml,
// so deleting one fails the survey instead of narrowing the BOM.
var declaredRequiredComponents = sets.New("agentgateway", "grove", "runai-cluster")

// readDeclaredImages returns the launched images of the entry that
// bom.DeclaredImages.ChartFor selects in c's images.yaml for c's registry
// repository, chart and version, or nil when c has no images.yaml. It returns
// an ErrCodeNotFound error when c is in declaredRequiredComponents and has no
// images.yaml, an ErrCodeInvalidRequest error when the file is invalid, when
// no entry or several entries apply, when c deploys no Helm chart, or when c
// is in declaredRequiredComponents and the entry lists no launched images,
// and an ErrCodeInternal error when the recipes directory cannot be opened.
func readDeclaredImages(repoRoot string, c component, version string) ([]bom.DeclaredImage, error) {
	d, found, err := loadDeclaredImages(repoRoot, c.Name)
	if err != nil {
		return nil, err
	}
	if !found {
		if declaredRequiredComponents.Has(c.Name) {
			return nil, missingDeclaredImages(c.Name)
		}
		return nil, nil
	}
	if c.kind() != kindHelm {
		return nil, declaredWithoutChart(c.Name)
	}
	entry, err := d.ChartFor(c.Helm.DefaultRepository, c.effectiveChart(), version)
	if err != nil {
		return nil, err
	}
	if len(entry.Launched) == 0 && declaredRequiredComponents.Has(c.Name) {
		return nil, missingLaunchedImages(c.Name, version)
	}
	return entry.Launched, nil
}

// loadDeclaredImages returns the parsed images.yaml of the named component
// under repoRoot. found is false when the component has none. It returns an
// ErrCodeInvalidRequest error when the file is invalid, and an
// ErrCodeInternal error when the recipes directory cannot be opened.
func loadDeclaredImages(repoRoot, name string) (d *bom.DeclaredImages, found bool, err error) {
	root, err := os.OpenRoot(filepath.Join(repoRoot, "recipes"))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errors.Wrap(errors.ErrCodeInternal, "open recipes root", err)
	}
	defer root.Close() // read-only handle
	data, err := readBoundedFile(root, path.Join("components", name, bom.DeclaredImagesFile))
	if stderrors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	d, err = bom.ParseDeclaredImages(name, data)
	if err != nil {
		return nil, false, err
	}
	return d, true, nil
}

// declaredWithoutChart returns the ErrCodeInvalidRequest error for an
// images.yaml on a component whose registry entry deploys no Helm chart.
func declaredWithoutChart(name string) error {
	return errors.NewWithContext(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("component %q declares images in %s but deploys no Helm chart", name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}

// missingLaunchedImages returns the ErrCodeInvalidRequest error for a
// component in declaredRequiredComponents whose entry for version lists no
// launched images.
func missingLaunchedImages(name, version string) error {
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q lists no launched images for chart version %s in recipes/components/%s/%s, which "+
			"declaredRequiredComponents requires. Restore them, or, if its operator no longer launches images its "+
			"chart does not render, remove the component from declaredRequiredComponents in tools/bom/declared.go",
		name, version, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}

// missingDeclaredImages returns the ErrCodeNotFound error for a component in
// declaredRequiredComponents that has no images.yaml.
func missingDeclaredImages(name string) error {
	return errors.NewWithContext(errors.ErrCodeNotFound, fmt.Sprintf(
		"component %q has no recipes/components/%s/%s, which declaredRequiredComponents requires. Restore it, or, "+
			"if its operator no longer launches images its chart does not render, remove the component from "+
			"declaredRequiredComponents in tools/bom/declared.go",
		name, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}
