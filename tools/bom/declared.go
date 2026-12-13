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
// images.yaml, an ErrCodeInvalidRequest error when the file is invalid, has
// manifests entries or an image with enabledBy, has no entry or several
// entries that apply, or belongs to a component that deploys no Helm chart,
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
	if len(d.Manifests) > 0 {
		return nil, declaredManifests(c.Name)
	}
	if gatedErr := declaredEnabledBy(c.Name, d); gatedErr != nil {
		return nil, gatedErr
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
// its image or that reads a value from a manifest. It also returns the errors
// of loadBaseValues.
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
		if reads := manifestReads(templated, chartRender, renders[1:]); len(reads) > 0 {
			return errors.NewWithContext(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %s template depends on the component's manifests at chart version %s: %s",
					c.Name, bom.DeclaredImagesFile, c.Helm.DefaultVersion, strings.Join(reads, "; ")),
				map[string]any{componentContextKey: c.Name})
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

// probeValue replaces each value a template can read from a manifest container.
const probeValue = "aicr-probe.invalid/probe:probe"

// manifestReads names each image in templated whose template reads a value
// from manifestRenders, given that each resolves to its image in chartRender
// plus manifestRenders. aicr mirror list reads the chart render alone, so it
// could list such an image at a fallback without a warning. A template reads
// a manifest value when it does not resolve to its image in chartRender
// alone, or once probeContainers replaces the values of manifestRenders.
func manifestReads(templated []bom.DeclaredImage, chartRender []byte, manifestRenders [][]byte) []string {
	probed := [][]byte{chartRender}
	for _, r := range manifestRenders {
		p, err := probeContainers(r)
		if err != nil {
			return []string{err.Error()}
		}
		probed = append(probed, p)
	}
	chartOnly, err := bom.IndexRenderedContainers(chartRender)
	if err != nil {
		return []string{err.Error()}
	}
	containers, err := bom.IndexRenderedContainers(probed...)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, d := range templated {
		if !resolvesTo(d, chartOnly) || !resolvesTo(d, containers) {
			problems = append(problems, fmt.Sprintf(
				"template of %s reads a value from a component manifest, which aicr mirror list does not read", d.Image))
		}
	}
	return problems
}

// resolvesTo reports whether d resolves to its image in rc.
func resolvesTo(d bom.DeclaredImage, rc *bom.RenderedContainers) bool {
	got, err := d.Resolve(rc)
	return err == nil && got == d.Image
}

// probeContainers returns the YAML documents of data with every container
// image, arg, command and env value replaced by probeValue. A flag written as
// FLAG=value keeps FLAG, and an arg that starts with "-" and has no value is
// kept, so a template still finds the flag and reads the probe as its value.
func probeContainers(data []byte) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	encoded := false
	err := bom.EachYAMLDocument(data, func(doc *yaml.Node) error {
		probeNode(doc, map[*yaml.Node]bool{})
		encoded = true
		return enc.Encode(doc)
	})
	if err != nil {
		return nil, err
	}
	// Close fails on an encoder that encoded nothing, as for a manifest the
	// base values gate off.
	if !encoded {
		return nil, nil
	}
	if err := enc.Close(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode probed manifest", err)
	}
	return out.Bytes(), nil
}

// probeNode probes the containers under n. seen holds the mappings already
// probed, since yaml.v3 does not reject a merge cycle in a yaml.Node.
func probeNode(n *yaml.Node, seen map[*yaml.Node]bool) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i].Value, dealiasNode(n.Content[i+1])
			if (key == "containers" || key == "initContainers") && val.Kind == yaml.SequenceNode {
				for _, c := range val.Content {
					probeContainer(dealiasNode(c), seen)
				}
			}
		}
	}
	for _, c := range n.Content {
		probeNode(c, seen)
	}
}

// probeContainer probes container c and the mappings it merges, which the
// resolver reads through YAML merge keys.
func probeContainer(c *yaml.Node, seen map[*yaml.Node]bool) {
	if c.Kind != yaml.MappingNode || seen[c] {
		return
	}
	seen[c] = true
	for i := 0; i+1 < len(c.Content); i += 2 {
		key, val := c.Content[i].Value, dealiasNode(c.Content[i+1])
		switch {
		case key == "<<":
			for _, m := range mergeSources(val) {
				probeContainer(m, seen)
			}
		case key == "image":
			setProbe(val, "")
		case (key == "args" || key == "command") && val.Kind == yaml.SequenceNode:
			for _, a := range val.Content {
				a = dealiasNode(a)
				flag, _, hasValue := strings.Cut(a.Value, "=")
				switch {
				case !strings.HasPrefix(a.Value, "-"):
					setProbe(a, "")
				case hasValue:
					setProbe(a, flag+"=")
				}
			}
		case key == "env" && val.Kind == yaml.SequenceNode:
			for _, e := range val.Content {
				probeEnv(dealiasNode(e), seen)
			}
		}
	}
}

// probeEnv probes the value of env entry e and of the mappings it merges.
func probeEnv(e *yaml.Node, seen map[*yaml.Node]bool) {
	if e.Kind != yaml.MappingNode || seen[e] {
		return
	}
	seen[e] = true
	for i := 0; i+1 < len(e.Content); i += 2 {
		switch e.Content[i].Value {
		case "value":
			setProbe(dealiasNode(e.Content[i+1]), "")
		case "<<":
			for _, m := range mergeSources(dealiasNode(e.Content[i+1])) {
				probeEnv(m, seen)
			}
		}
	}
}

// mergeSources returns the mappings a YAML merge key value n names, one or a
// sequence of them.
func mergeSources(n *yaml.Node) []*yaml.Node {
	if n.Kind != yaml.SequenceNode {
		return []*yaml.Node{n}
	}
	out := make([]*yaml.Node, 0, len(n.Content))
	for _, c := range n.Content {
		out = append(out, dealiasNode(c))
	}
	return out
}

// setProbe sets scalar n to prefix followed by probeValue.
func setProbe(n *yaml.Node, prefix string) {
	if n.Kind == yaml.ScalarNode {
		n.Value, n.Tag, n.Style = prefix+probeValue, "!!str", 0
	}
}

func dealiasNode(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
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

// declaredManifests returns the ErrCodeInvalidRequest error for an images.yaml
// with manifests entries.
func declaredManifests(name string) error {
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q has manifests entries in recipes/components/%s/%s, which neither make bom-docs nor "+
			"TestDeclaredImagesAnchored reads yet", name, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}

// declaredEnabledBy returns the ErrCodeInvalidRequest error for d, the
// images.yaml of the named component, when an image of a charts entry has
// enabledBy, and nil otherwise. The parser rejects the key on a manifests
// entry.
func declaredEnabledBy(name string, d *bom.DeclaredImages) error {
	gated := func(image string) error {
		return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q gates image %s with enabledBy in recipes/components/%s/%s, which neither make "+
				"bom-docs nor TestDeclaredImagesAnchored reads yet", name, image, name, bom.DeclaredImagesFile),
			map[string]any{componentContextKey: name})
	}
	for _, c := range d.Charts {
		for _, i := range c.Launched {
			if i.EnabledBy != nil {
				return gated(i.Image)
			}
		}
		for _, i := range c.Rendered {
			if i.EnabledBy != nil {
				return gated(i.Image)
			}
		}
	}
	return nil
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
