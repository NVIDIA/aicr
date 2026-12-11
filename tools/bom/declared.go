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
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// declaredRequiredComponents holds bom.LaunchingComponents. Each must keep an
// images.yaml, so deleting one fails the survey instead of narrowing the BOM.
var declaredRequiredComponents = sets.New(bom.LaunchingComponents()...)

// readDeclaredImages returns the launched images of the entry that
// bom.DeclaredImages.ChartFor selects in c's images.yaml for c's registry
// repository, chart and version, or nil when c has no images.yaml. It returns
// an ErrCodeNotFound error when c is in declaredRequiredComponents and has no
// images.yaml, an ErrCodeInvalidRequest error when the file is invalid, when
// no entry or several entries apply, or when c deploys no Helm chart, and an
// ErrCodeInternal error when the recipes directory cannot be opened.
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
	return entry.Launched, nil
}

// verifyTemplates checks that each image in declared with a template resolves
// to its image in chartRender plus manifests, the contents of c's manifests
// keyed by path, each rendered with c's values.yaml as the local-format
// deployers render it. It returns an ErrCodeInvalidRequest error naming every manifest that
// does not render. When they all render, the error carries the decode error
// of a render that is not YAML, or names every image that does not resolve to
// its image, or that resolves to another reference in chartRender alone. It
// also returns the errors of loadBaseValues.
func verifyTemplates(repoRoot string, c component, declared []bom.DeclaredImage, chartRender []byte,
	manifests map[string][]byte) error {

	var templated []bom.DeclaredImage
	for _, d := range declared {
		if d.Template != "" {
			templated = append(templated, d)
		}
	}
	if len(templated) == 0 {
		return nil
	}
	renders := [][]byte{chartRender}
	var problems []string
	if len(manifests) > 0 {
		values, err := loadBaseValues(repoRoot, c.Name)
		if err != nil {
			return err
		}
		input := manifest.RenderInput{
			ComponentName: c.Name,
			Namespace:     c.Helm.DefaultNamespace,
			// The local-format deployers name the chart without its repository
			// prefix. Flux renders manifests in a generated <name>-pre or
			// <name>-post chart instead, with that name and the AICR version.
			ChartName:    path.Base(c.effectiveChart()),
			ChartVersion: deployer.NormalizeVersionWithDefault(helm.ChartVersion(c.Helm.DefaultRepository, c.Helm.DefaultVersion)),
			Values:       values,
		}
		for _, p := range slices.Sorted(maps.Keys(manifests)) {
			out, renderErr := manifest.Render(manifests[p], input)
			if renderErr != nil {
				problems = append(problems, fmt.Sprintf("render %s: %v", p, renderErr))
				continue
			}
			renders = append(renders, out)
		}
	}
	if len(problems) == 0 {
		containers, err := bom.IndexRenderedContainers(renders...)
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			for _, d := range templated {
				got, resolveErr := d.Resolve(containers)
				switch {
				case resolveErr != nil:
					problems = append(problems, resolveErr.Error())
				case got != d.Image:
					problems = append(problems, fmt.Sprintf("template of %s resolves to %s", d.Image, got))
				}
			}
		}
	}
	if len(problems) == 0 && len(manifests) > 0 {
		// aicr mirror list resolves against the chart render alone, and lists
		// what a template resolves to there without a warning.
		if chartOnly, err := bom.IndexRenderedContainers(chartRender); err == nil {
			for _, d := range templated {
				if got, resolveErr := d.Resolve(chartOnly); resolveErr == nil && got != d.Image {
					problems = append(problems, fmt.Sprintf(
						"template of %s resolves to %s in the chart render alone, which aicr mirror list reads", d.Image, got))
				}
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("component %q: %s template does not match the render of chart version %s: %s",
			c.Name, bom.DeclaredImagesFile, c.Helm.DefaultVersion, strings.Join(problems, "; ")),
		map[string]any{componentContextKey: c.Name})
}

// loadBaseValues returns the named component's values.yaml under repoRoot, or
// an empty map when it has none. It returns an ErrCodeInvalidRequest error
// when the file does not parse, and an ErrCodeInternal error when the recipes
// directory cannot be opened.
func loadBaseValues(repoRoot, name string) (map[string]any, error) {
	root, err := os.OpenRoot(filepath.Join(repoRoot, "recipes"))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "open recipes root", err)
	}
	defer root.Close() // read-only handle
	rel := recipe.BaseValuesFile(name)
	data, err := readBoundedFile(root, rel)
	if stderrors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse "+rel, err)
	}
	return values, nil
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

// missingDeclaredImages returns the ErrCodeNotFound error for a component in
// declaredRequiredComponents that has no images.yaml.
func missingDeclaredImages(name string) error {
	return errors.NewWithContext(errors.ErrCodeNotFound, fmt.Sprintf(
		"component %q has no recipes/components/%s/%s, which bom.LaunchingComponents requires. Restore it, or, "+
			"if its operator no longer launches images its chart does not render, remove the component from "+
			"launchingComponents in pkg/bom/declared.go",
		name, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}
