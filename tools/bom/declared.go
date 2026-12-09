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
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
)

// declaredRequiredComponents names the components that deploy images no
// default render shows, ones an operator launches or a chart renders only
// behind a value the default values leave off. Each must keep an images.yaml, so
// deleting one fails the survey instead of narrowing the BOM.
var declaredRequiredComponents = sets.New(
	"agentgateway",
	"dynamo-platform",
	"grove",
	"knative-serving",
	"kube-prometheus-stack",
	"kubeflow-training-operator",
	"network-operator",
	"nodewright-operator",
	"runai-cluster",
)

// readDeclaredImages returns the images c's images.yaml declares for the
// surveyed version, or nil when c has no images.yaml and is not in
// declaredRequiredComponents. rendered holds the images the survey already
// found, which identify the operator image of a manifest-only component.
//
// The BOM renders a version variant from the registry repository, so a Helm
// component's entry is found with bom.DeclaredImages.ChartFor, which matches a
// chart from another repository by name and version. Values entries are
// selected by c's values.yaml. Every declared image is listed whatever its
// enabledBy path, since the BOM lists what a component can deploy. A file with
// no entry for the surveyed version or value fails the survey.
func readDeclaredImages(repoRoot string, c component, version string, rendered []string) ([]bom.DeclaredImage, error) {
	d, found, err := loadDeclaredImages(repoRoot, c.Name)
	if err != nil || !found {
		return nil, err
	}

	dep := bom.Deployment{Images: rendered}
	if c.kind() == kindHelm {
		dep.Repository, dep.Chart, dep.Version = c.Helm.DefaultRepository, c.effectiveChart(), version
	}
	if len(d.Values) > 0 {
		values, valuesErr := loadComponentValues(repoRoot, c.Name)
		if valuesErr != nil {
			return nil, valuesErr
		}
		dep.Lookup = func(p string) (any, bool) { return pkgcomponent.GetValueByPath(values, p) }
	}
	return d.ImagesFor(dep)
}

// loadComponentValues returns the named component's values.yaml, or an empty
// map when it has none.
func loadComponentValues(repoRoot, name string) (map[string]any, error) {
	p := path.Join("components", name, "values.yaml")
	data, err := readRecipesFile(repoRoot, p)
	if stderrors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse "+p, err)
	}
	return values, nil
}

// verifyEnabledBy renders c once for each enabledBy path in declared, with
// that path set to true. Each image gated on the path must appear in a scalar
// value of that render and in none of defaultRender, the render with c's
// values.yaml alone, so the path is the value the chart gates the image on.
// A gated image with a template must instead resolve to its image in that
// render plus manifests, the component's other manifests, and must neither
// appear in nor resolve to its image in defaultRender.
// A failed render is a warning, which fails a strict run.
func verifyEnabledBy(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	declared []bom.DeclaredImage, defaultRender []byte, manifests [][]byte) ([]string, error) {

	gated := map[string][]bom.DeclaredImage{}
	for _, d := range declared {
		if d.EnabledBy != "" {
			gated[d.EnabledBy] = append(gated[d.EnabledBy], d)
		}
	}
	if len(gated) == 0 {
		return nil, nil
	}
	defaultValues, err := renderedScalars(defaultRender)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q: parse default render", c.Name), err,
			map[string]any{componentContextKey: c.Name})
	}
	defaultContainers, err := bom.IndexRenderedContainers(defaultRender)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q: index default render", c.Name), err,
			map[string]any{componentContextKey: c.Name})
	}
	var warnings, problems []string
	for _, p := range slices.Sorted(maps.Keys(gated)) {
		values := map[string]any{}
		pkgcomponent.SetValueByPath(values, p, true)
		out, renderWarnings := renderHelmComponent(ctx, repoRoot, c, r, values)
		if len(renderWarnings) > 0 {
			for _, w := range renderWarnings {
				warnings = append(warnings, fmt.Sprintf("render with %s=true: %s", p, w))
			}
			continue
		}
		gatedValues, err := renderedScalars(out)
		if err != nil {
			problems = append(problems, fmt.Sprintf("parse render with %s=true: %v", p, err))
			continue
		}
		var templated []bom.DeclaredImage
		for _, d := range gated[p] {
			switch {
			case d.Template != "":
				templated = append(templated, d)
			case !anyContainsRef(gatedValues, d.Image):
				problems = append(problems, fmt.Sprintf("%s does not render with %s=true", d.Image, p))
			}
			if anyContainsRef(defaultValues, d.Image) || resolvesIn(d, defaultContainers) {
				problems = append(problems, fmt.Sprintf("%s renders without %s=true", d.Image, p))
			}
		}
		for _, problem := range templateProblems(templated, append([][]byte{out}, manifests...)...) {
			problems = append(problems, fmt.Sprintf("render with %s=true: %s", p, problem))
		}
	}
	if len(problems) > 0 {
		return warnings, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q: %s enabledBy does not match chart version %s: %s",
				c.Name, bom.DeclaredImagesFile, c.Helm.DefaultVersion, strings.Join(problems, "; ")),
			map[string]any{componentContextKey: c.Name})
	}
	return warnings, nil
}

// verifyTemplates checks that each ungated image in declared with a template
// resolves to its image in renders, the default render and manifests of c. A
// gated image is checked by verifyEnabledBy against the render that enables
// it.
func verifyTemplates(c component, declared []bom.DeclaredImage, renders [][]byte) error {
	var templated []bom.DeclaredImage
	for _, d := range declared {
		if d.EnabledBy == "" && d.Template != "" {
			templated = append(templated, d)
		}
	}
	problems := templateProblems(templated, renders...)
	if len(problems) == 0 {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("component %q: %s template does not match the default render: %s",
			c.Name, bom.DeclaredImagesFile, strings.Join(problems, "; ")),
		map[string]any{componentContextKey: c.Name})
}

// resolvesIn reports whether d has a template that resolves to d.Image in rc.
func resolvesIn(d bom.DeclaredImage, rc *bom.RenderedContainers) bool {
	if d.Template == "" {
		return false
	}
	got, err := d.Resolve(rc)
	return err == nil && got == d.Image
}

// templateProblems returns, for each image in templated, why its template
// does not resolve to its image in renders.
func templateProblems(templated []bom.DeclaredImage, renders ...[]byte) []string {
	if len(templated) == 0 {
		return nil
	}
	containers, err := bom.IndexRenderedContainers(renders...)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, d := range templated {
		got, resolveErr := d.Resolve(containers)
		switch {
		case resolveErr != nil:
			problems = append(problems, resolveErr.Error())
		case got != d.Image:
			problems = append(problems, fmt.Sprintf("template of %s resolves to %s", d.Image, got))
		}
	}
	return problems
}

// renderedScalars returns the value of every scalar node in the YAML
// documents of data, mapping keys and comments excluded.
func renderedScalars(data []byte) ([][]byte, error) {
	var values [][]byte
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		switch n.Kind {
		case yaml.ScalarNode:
			values = append(values, []byte(n.Value))
		case yaml.MappingNode:
			for i := 1; i < len(n.Content); i += 2 {
				walk(n.Content[i])
			}
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range n.Content {
				walk(child)
			}
		case yaml.AliasNode:
			// The anchored node it repeats is walked where it is defined.
		}
	}
	err := bom.EachYAMLDocument(data, func(doc *yaml.Node) error {
		walk(doc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

// anyContainsRef reports whether any of values holds ref, as containsRef
// matches it.
func anyContainsRef(values [][]byte, ref string) bool {
	return slices.ContainsFunc(values, func(v []byte) bool { return containsRef(v, ref) })
}

// containsRef reports whether data holds an image reference that normalizes
// to the same reference as ref, so nats:2.10 and docker.io/library/nats:2.10
// match each other but not quay.io/x/nats:2.10 or nats:2.10.1, and nats
// matches nats:latest. Every such form contains the last path segment of
// ref's repository, so only tokens holding it are compared.
func containsRef(data []byte, ref string) bool {
	want := normalizeRef(ref)
	name := ref[strings.LastIndexByte(ref, '/')+1:]
	if i := strings.IndexAny(name, ":@"); i >= 0 {
		name = name[:i]
	}
	needle := []byte(name)
	notRef := func(r rune) bool { return !isRefRune(r) }
	return slices.ContainsFunc(bytes.FieldsFunc(data, notRef), func(token []byte) bool {
		return bytes.Contains(token, needle) && normalizeRef(string(token)) == want
	})
}

// normalizeRef returns the fully qualified form of ref, with a name-only ref
// tagged latest, or ref itself when it does not parse.
func normalizeRef(ref string) string {
	if named, err := reference.ParseNormalizedNamed(ref); err == nil {
		return reference.TagNameOnly(named).String()
	}
	return ref
}

// isRefRune reports whether r can appear in an image reference.
func isRefRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-:/@", r)
}

// loadDeclaredImages reads and parses the named component's images.yaml.
// found is false for an absent file, which is an error only for a component
// in declaredRequiredComponents.
func loadDeclaredImages(repoRoot, name string) (d *bom.DeclaredImages, found bool, err error) {
	data, err := readRecipesFile(repoRoot, path.Join("components", name, bom.DeclaredImagesFile))
	switch {
	case stderrors.Is(err, fs.ErrNotExist) && declaredRequiredComponents.Has(name):
		return nil, false, errors.WrapWithContext(errors.ErrCodeNotFound,
			bom.DeclaredImagesFile+" is required for this component but absent", err,
			map[string]any{componentContextKey: name})
	case stderrors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	d, err = bom.ParseDeclaredImages(name, data)
	if err != nil {
		return nil, false, err
	}
	return d, true, nil
}

// readRecipesFile reads rel, a path under repoRoot's recipes directory, with
// readBoundedFile.
func readRecipesFile(repoRoot, rel string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Join(repoRoot, "recipes"))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "open recipes root", err)
	}
	defer root.Close() // read-only handle
	return readBoundedFile(root, rel)
}
