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
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/kustomize/api/provider"
	"sigs.k8s.io/kustomize/api/resmap"
	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/localformat"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// declaredRequiredComponents holds bom.LaunchingComponents. Each must keep an
// images.yaml, so deleting one fails the survey instead of narrowing the BOM.
var declaredRequiredComponents = sets.New(bom.LaunchingComponents()...)

// readDeclaredImages returns the launched images that bom.DeclaredImages.LaunchedFor
// selects in c's images.yaml for c's registry repository, chart and version,
// or, for a manifest component, for the container images c's embedded
// manifests run, which manifestImages returns. It calls manifestImages only
// for a manifest component that has the file, so a component with no
// declarations never needs its manifests to render. It returns nil when c has
// no images.yaml. It returns:
//   - an ErrCodeNotFound error when c is in declaredRequiredComponents and has
//     no images.yaml;
//   - an ErrCodeInvalidRequest error when the file is invalid, belongs to a
//     Kustomize component, has a rendered image with enabledBy or a template
//     on a manifests entry, or has no entry or several entries that apply;
//   - an ErrCodeInvalidRequest error when c's values.yaml sets the enabledBy
//     of a returned image to a value bom.GateOn refuses;
//   - an ErrCodeInternal error when the recipes directory cannot be opened;
//   - the errors of loadBaseValues and manifestImages.
func readDeclaredImages(repoRoot string, c component, version string,
	manifestImages func() ([]string, error)) ([]bom.DeclaredImage, error) {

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
	if c.kind() == kindKustomize {
		return d.LaunchedFor(bom.DeployedComponent{Type: kindKustomize})
	}
	if err = renderedEnabledBy(c.Name, d); err != nil {
		return nil, err
	}
	if err = manifestTemplate(c.Name, d); err != nil {
		return nil, err
	}
	var images []string
	if c.kind() == kindManifest {
		if images, err = manifestImages(); err != nil {
			return nil, err
		}
	}
	launched, err := d.LaunchedFor(bom.DeployedComponent{
		Type:           c.kind(),
		Repository:     c.Helm.DefaultRepository,
		Chart:          c.effectiveChart(),
		Version:        version,
		ManifestImages: images,
	})
	if err != nil {
		return nil, err
	}
	if err = checkGates(repoRoot, c, launched); err != nil {
		return nil, err
	}
	return launched, nil
}

// checkGates returns an ErrCodeInvalidRequest error naming the first image in
// launched whose enabledBy bom.GateOn cannot read from c's values.yaml, such
// as one the values set to a value that is not a bool. When an image in
// launched has enabledBy, it also returns the errors of loadBaseValues.
func checkGates(repoRoot string, c component, launched []bom.DeclaredImage) error {
	var (
		values map[string]any
		loaded bool
	)
	for _, i := range launched {
		if i.EnabledBy == nil {
			continue
		}
		if !loaded {
			var err error
			if values, err = loadBaseValues(repoRoot, c.Name); err != nil {
				return err
			}
			loaded = true
		}
		// The BOM lists the image and checks its template with the gate on
		// whatever the values hold, so only a value GateOn refuses matters.
		if _, err := bom.GateOn(i.EnabledBy, values); err != nil {
			return errors.WrapWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"component %q: the enabledBy of launched image %s in recipes/components/%s/%s cannot be read "+
					"from recipes/%s", c.Name, i.Image, c.Name, bom.DeclaredImagesFile, recipe.BaseValuesFile(c.Name)),
				err, map[string]any{componentContextKey: c.Name})
		}
	}
	return nil
}

// renderedEnabledBy returns an ErrCodeInvalidRequest error naming the first
// rendered image of a charts entry in d, the images.yaml of the named
// component, that has enabledBy, taking entries in file order, and nil when
// none has.
func renderedEnabledBy(name string, d *bom.DeclaredImages) error {
	for _, c := range d.Charts {
		for _, i := range c.Rendered {
			if i.EnabledBy != nil {
				return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"component %q gates rendered image %s with enabledBy in recipes/components/%s/%s, which the "+
						"rendered pin check of make bom-docs does not read yet", name, i.Image, name,
					bom.DeclaredImagesFile), map[string]any{componentContextKey: name})
			}
		}
	}
	return nil
}

// verifyTemplates checks that each image in declared with a template resolves
// to its image in chartRender plus manifests, the contents of c's manifests
// keyed by path, each rendered with c's values.yaml as the local-format
// deployers render it. An image with enabledBy resolves instead against the
// chart r renders and the manifests, each with c's values.yaml and that gate
// on. It returns the error checkTemplates returns for the first gate whose
// images fail, taking images with no gate first and then gates in sorted
// order. It returns an ErrCodeInvalidRequest error naming the gate and its
// images when the chart does not render with the gate on, and an error when
// ctx ends or a render times out or is canceled. It also returns the errors of
// loadBaseValues and pkgcomponent.ApplyTypedOverrides.
func verifyTemplates(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	declared []bom.DeclaredImage, chartRender []byte, manifests map[string][]byte) error {

	byGate := map[string][]bom.DeclaredImage{}
	for _, d := range declared {
		if d.Template == "" {
			continue
		}
		gate := ""
		if d.EnabledBy != nil {
			gate = *d.EnabledBy
		}
		byGate[gate] = append(byGate[gate], d)
	}
	for _, gate := range slices.Sorted(maps.Keys(byGate)) {
		templated := byGate[gate]
		on := bom.GateValues(templated[0].EnabledBy)
		render := chartRender
		if gate != "" {
			var err error
			if render, err = gatedRender(ctx, repoRoot, c, r, on, gate, templated); err != nil {
				return err
			}
		}
		if err := checkTemplates(repoRoot, c, templated, render, manifests, on, gate); err != nil {
			return err
		}
	}
	return nil
}

// gatedRender returns the chart r renders for c with on, the dotted paths that
// turn gate on, over c's values.yaml. It returns an ErrCodeInvalidRequest
// error naming gate and templated, the images it turns on, when the chart does
// not render that way, and an ErrCodeTimeout or ErrCodeCanceled error naming
// c and gate when ctx ends or the render times out or is canceled. It also
// returns the errors of pkgcomponent.ApplyTypedOverrides.
func gatedRender(ctx context.Context, repoRoot string, c component, r helm.Renderer, on map[string]any,
	gate string, templated []bom.DeclaredImage) ([]byte, error) {

	values := map[string]any{}
	if err := pkgcomponent.ApplyTypedOverrides(values, on); err != nil {
		return nil, err
	}
	in, warnings := helmChartInput(repoRoot, c, values)
	out, err := r.Render(ctx, in)
	msg := fmt.Sprintf("component %q: render with %s on", c.Name, gate)
	switch {
	case ctx.Err() != nil:
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, msg)
	case stderrors.Is(err, errors.New(errors.ErrCodeTimeout, "")):
		return nil, errors.WrapWithContext(errors.ErrCodeTimeout, msg, err, map[string]any{componentContextKey: c.Name})
	case stderrors.Is(err, errors.New(errors.ErrCodeCanceled, "")):
		return nil, errors.WrapWithContext(errors.ErrCodeCanceled, msg, err, map[string]any{componentContextKey: c.Name})
	case err != nil:
		warnings = append(warnings, err.Error())
	}
	if len(warnings) == 0 {
		return out, nil
	}
	images := make([]string, 0, len(templated))
	for _, d := range templated {
		images = append(images, d.Image)
	}
	return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q: chart version %s does not render with %s on, the enabledBy of %s in recipes/components/%s/%s: %s",
		c.Name, c.Helm.DefaultVersion, gate, strings.Join(images, ", "), c.Name, bom.DeclaredImagesFile,
		strings.Join(warnings, "; ")), map[string]any{componentContextKey: c.Name})
}

// checkTemplates checks that each image in templated resolves to its image in
// chartRender plus manifests, the contents of c's manifests keyed by path, each
// rendered with c's values.yaml and on, the dotted paths that turn gate on, as
// the local-format deployers render it. gate and on are empty for images with
// no enabledBy. It returns an ErrCodeInvalidRequest error naming every manifest
// that does not render. When they all render, the error carries the decode
// error of a render that is not YAML, or names every image that does not
// resolve to its image or that reads a value from a manifest. It also returns
// the errors of loadBaseValues and pkgcomponent.ApplyTypedOverrides.
func checkTemplates(repoRoot string, c component, templated []bom.DeclaredImage, chartRender []byte,
	manifests map[string][]byte, on map[string]any, gate string) error {

	renders := [][]byte{chartRender}
	var problems []string
	if len(manifests) > 0 {
		input, err := manifestRenderInput(repoRoot, c)
		if err != nil {
			return err
		}
		if len(on) > 0 {
			// A values.yaml that is a null document loads as a nil map.
			if input.Values == nil {
				input.Values = map[string]any{}
			}
			if err = pkgcomponent.ApplyTypedOverrides(input.Values, on); err != nil {
				return err
			}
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
	version := "chart version " + c.Helm.DefaultVersion
	if gate != "" {
		version += " with " + gate + " on"
	}
	if len(problems) == 0 && len(manifests) > 0 {
		if reads := manifestReads(templated, chartRender, renders[1:]); len(reads) > 0 {
			return errors.NewWithContext(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %s template depends on the component's manifests at %s: %s",
					c.Name, bom.DeclaredImagesFile, version, strings.Join(reads, "; ")),
				map[string]any{componentContextKey: c.Name})
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("component %q: %s template does not match the render of %s: %s",
			c.Name, bom.DeclaredImagesFile, version, strings.Join(problems, "; ")),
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
// an empty map when it has none. A values.yaml that is a null document
// returns a nil map. It returns an ErrCodeInvalidRequest error when the file
// does not parse or holds more than one YAML document, and an ErrCodeInternal
// error when the recipes directory cannot be opened. A file of more than one
// document is refused because the recipe engine reads only the first and helm
// merges them all.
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
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&values); err != nil && !stderrors.Is(err, io.EOF) {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse "+rel, err)
	}
	var trailing any
	switch err := dec.Decode(&trailing); {
	case err == nil:
		return nil, errors.New(errors.ErrCodeInvalidRequest, rel+" holds more than one YAML document")
	case !stderrors.Is(err, io.EOF):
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

// manifestRenderInput returns the input that renders c's manifests with c's
// values.yaml as the local-format deployers render them. It returns the errors
// of loadBaseValues.
func manifestRenderInput(repoRoot string, c component) (manifest.RenderInput, error) {
	values, err := loadBaseValues(repoRoot, c.Name)
	if err != nil {
		return manifest.RenderInput{}, err
	}
	chart := c.effectiveChart()
	if chart == "" {
		chart = c.Name
	}
	return manifest.RenderInput{
		ComponentName: c.Name,
		Namespace:     c.Helm.DefaultNamespace,
		// The local-format deployers name the chart without its repository
		// prefix, and a component with no chart by its own name. Flux renders
		// manifests in a generated chart instead, with the AICR version:
		// <name>-pre for pre-manifests, <name>-post beside a chart or source,
		// and <name> for a component with neither.
		ChartName:    path.Base(chart),
		ChartVersion: deployer.NormalizeVersionWithDefault(helm.ChartVersion(c.Helm.DefaultRepository, c.Helm.DefaultVersion)),
		Values:       values,
	}, nil
}

// manifestContainerImages returns the container images of files, the contents
// of c's manifests keyed by path, each rendered with c's values.yaml as the
// local-format deployers render it, as renderManifestImages returns them, with
// no Flux check, since files need not form any chart Flux packages. It also
// returns the errors of loadBaseValues and renderManifestImages.
func manifestContainerImages(repoRoot string, c component, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	input, err := manifestRenderInput(repoRoot, c)
	if err != nil {
		return nil, err
	}
	return renderManifestImages(c.Name, input, files, nil, nil)
}

// renderManifestImages returns the container images of files, the contents of
// the named component's manifests keyed by path, each rendered with input as
// the local-format deployers render it, as bom.ExtractContainerImagesFromYAML
// returns them. Only a container image the render runs is evidence of the
// operator a manifests entry keys on, so an image in a branch the values turn
// off does not count, and one a value supplies does.
//
// primary and pre, when non-empty, name the manifests and pre-manifests of one
// deployment, which are also rendered as Flux renders them, each set as one
// chart, <name> and <name>-pre, in the deployment's namespace, with no
// component key under .Values when input has no values.
//
// It returns an ErrCodeInvalidRequest error when:
//   - a file uses what templateRead looks for, which Flux can render
//     differently;
//   - a file does not render or decode, or its render still holds a template
//     directive, which the local-format deployers render again at install;
//   - a file's render mentions helm.sh/hook, as hookMention reports;
//   - primary or pre is non-empty and input's values do not read as JSON, as
//     helm-controller reads them;
//   - primary or pre is non-empty and input names no namespace, since Flux then
//     installs in the namespace of its HelmRelease, which only the bundle sets;
//   - a file in primary or pre renders other container images as Flux renders
//     it, so Flux would run another operator, or does not post-render or
//     decode that way.
func renderManifestImages(name string, input manifest.RenderInput, files map[string][]byte,
	primary, pre sets.Set[string]) ([]string, error) {

	if input.Namespace == "" && primary.Len()+pre.Len() > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: a deployment of its "+
			"manifests names no namespace, so Flux installs it in the namespace of its HelmRelease, which "+
			"aicr bundle --flux-namespace sets, and a template could pick another operator image there. Set "+
			"the registry entry's defaultNamespace or the leaf recipe's namespace", name))
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if read := templateRead(files[p]); read != "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: %s uses %s in a "+
				"template action. A component with manifests entries may not call or define a named template, "+
				"call printf or a method of Helm's Values type, read .Chart other than .Chart.Name or .Release other than .Release.Namespace and "+
				".Release.Service, or use the root data . or $ as a value, since Flux can render those "+
				"differently", name, p, read))
		}
	}
	local := make(map[string][]string, len(files))
	var out []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		rendered, err := manifest.Render(files[p], input)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "render "+p, err)
		}
		images, err := renderedContainerImages(p, rendered)
		if err != nil {
			return nil, err
		}
		local[p] = images
		out = append(out, images...)
	}
	for _, chart := range []struct {
		paths sets.Set[string]
		name  string
	}{{primary, name}, {pre, name + "-pre"}} {
		if chart.paths.Len() == 0 {
			continue
		}
		chartFiles := make(map[string][]byte, chart.paths.Len())
		for p := range chart.paths {
			chartFiles[fluxTemplateName(chart.name, p)] = files[p]
		}
		fluxInput, err := fluxRenderInput(input, chart.name)
		if err != nil {
			return nil, err
		}
		if err := compareFluxRender(name, chart.name, chartFiles, fluxInput, local); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fluxRenderInput returns input set to render the manifests of the named chart
// as Flux renders them. The chart version is a probe, since Flux sets it to the
// AICR release, so an image that reads it renders differently than it does
// locally. The values are read as helm-controller reads them, as JSON, so each
// number in them is a float64. fluxRenderInput returns an
// ErrCodeInvalidRequest error when the values do not read that way.
func fluxRenderInput(input manifest.RenderInput, chart string) (manifest.RenderInput, error) {
	data, err := yaml.Marshal(input.Values)
	if err != nil {
		return manifest.RenderInput{}, errors.Wrap(errors.ErrCodeInvalidRequest,
			"encode the values of component "+input.ComponentName, err)
	}
	values := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &values); err != nil {
		return manifest.RenderInput{}, errors.Wrap(errors.ErrCodeInvalidRequest,
			"the values of component "+input.ComponentName+" do not read as helm-controller reads them", err)
	}
	input.Values = values
	input.ChartName = chart
	input.ChartVersion = "0.0.0-chart-probe"
	// Helm's default replaces an explicit false or zero with its fallback.
	input.SprigDefault = true
	// The HelmRelease sets no values when the deployment has none.
	input.OmitEmptyValues = true
	input.HelmMissingKey = true
	return input, nil
}

// fluxTemplateName returns the name Helm gives the template of the manifest
// at p in the named chart Flux packages.
func fluxTemplateName(chart, p string) string {
	return path.Join(chart, "templates", p)
}

// compareFluxRender renders chartFiles, the files of the named component's
// chart keyed by template name, as one chart with input, and returns an
// ErrCodeInvalidRequest error unless each file renders the container images
// local holds for its path, read as Flux applies them. It also returns one
// when a file's render mentions helm.sh/hook, as hookMention reports.
func compareFluxRender(name, chart string, chartFiles map[string][]byte, input manifest.RenderInput,
	local map[string][]string) error {

	rendered, err := manifest.RenderChart(chartFiles, input)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "render the manifests of component "+name+
			" as Flux renders them", err)
	}
	prefix := chart + "/templates/"
	for _, t := range slices.Sorted(maps.Keys(chartFiles)) {
		p := strings.TrimPrefix(t, prefix)
		var probed []string
		if r, ok := rendered[t]; ok {
			r = stripNoValue(r)
			reencoded, err := localformat.NormalizeYAMLDocs(r)
			if err != nil {
				return errors.Wrap(errors.ErrCodeInvalidRequest, "re-encode "+p+" as Flux renders it", err)
			}
			if err = hookMention(p, reencoded); err != nil {
				return err
			}
			applied, err := fluxPostRender(p, r)
			if err != nil {
				return err
			}
			if probed, err = containerImages(p, applied); err != nil {
				return err
			}
		}
		if !slices.Equal(local[p], probed) {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: the container "+
				"images of %s differ when rendered as Flux renders it, in the %s chart, so a manifests entry "+
				"cannot key on them", name, p, chart))
		}
	}
	return nil
}

// fluxPostRender returns rendered, the render of the manifest at p, as
// helm-controller's post-renderer passes it on. Every HelmRelease runs that
// post-renderer to add its origin labels, on each object of the render but
// its hooks. It reads the render into a kustomize resource map, which inlines
// the items of each object whose kind ends in List, and writes it back as
// YAML. A hook goes through it here too, so one that kustomize does not read
// fails though Flux would install it. fluxPostRender returns an
// ErrCodeInvalidRequest error naming p when kustomize does not read the
// render, such as one with an object that names no metadata.name.
func fluxPostRender(p string, rendered []byte) ([]byte, error) {
	factory := resmap.NewFactory(provider.NewDefaultDepProvider().GetResourceFactory())
	m, err := factory.NewResMapFromBytes(rendered)
	if err == nil {
		var out []byte
		if out, err = m.AsYaml(); err == nil {
			return out, nil
		}
	}
	return nil, errors.Wrap(errors.ErrCodeInvalidRequest, p+" does not read as Flux's post-renderer reads it", err)
}

// renderedContainerImages returns the container images of rendered, the render
// of the manifest at p, as the local-format deployers apply it. They write the
// render as localformat.NormalizeYAMLDocs re-encodes it, less any sync-phase
// hook annotations, and Helm then reads it. It returns an ErrCodeInvalidRequest
// error naming p when the render still holds a template directive, which the
// local-format deployers render again at install, and the errors hookMention
// and containerImages return.
func renderedContainerImages(p string, rendered []byte) ([]string, error) {
	rendered = stripNoValue(rendered)
	directive := errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s renders a template directive, which "+
		"the local-format deployers render again at install, so its container images cannot be known", p))
	if bytes.Contains(rendered, []byte("{{")) {
		return nil, directive
	}
	// The re-encoding turns an escape such as \u007b back into the brace it
	// stands for.
	reencoded, err := localformat.NormalizeYAMLDocs(rendered)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "extract container images from "+p, err)
	}
	if bytes.Contains(reencoded, []byte("{{")) {
		return nil, directive
	}
	if err := hookMention(p, reencoded); err != nil {
		return nil, err
	}
	return containerImages(p, reencoded)
}

// hookMention returns an ErrCodeInvalidRequest error naming p when reencoded, a
// render as yaml.v3 re-encodes it, mentions helm.sh/hook. Helm runs a hook
// only at its event and discards one whose event it does not know, so a
// component with manifests entries may not carry one. The check reads text,
// since Helm finds a hook by its own decode of each document, so it also
// refuses the name in a comment or a value.
func hookMention(p string, reencoded []byte) error {
	if bytes.Contains(reencoded, []byte("helm.sh/hook")) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s mentions helm.sh/hook. Helm runs a "+
			"hook only at its event and discards one whose event it does not know, so a component with "+
			"manifests entries may not carry one", p))
	}
	return nil
}

// stripNoValue returns rendered less the <no value> text/template prints for a
// value the values leave unset, which Helm's engine strips, so such an image
// renders empty.
func stripNoValue(rendered []byte) []byte {
	return bytes.ReplaceAll(rendered, []byte("<no value>"), nil)
}

// containerImages returns the container images of data, the manifest at p as a
// deployer applies it, as bom.ExtractContainerImagesFromYAML returns them, and
// its error wrapped to name p.
func containerImages(p string, data []byte) ([]string, error) {
	images, err := bom.ExtractContainerImagesFromYAML(data)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "extract container images from "+p, err)
	}
	return images, nil
}

// manifestTemplate returns an ErrCodeInvalidRequest error naming the first
// launched image of a manifests entry in d, the images.yaml of the named
// component, that has a template. Templates resolve only against a chart
// render, so one on a manifests entry would never be checked.
func manifestTemplate(name string, d *bom.DeclaredImages) error {
	for _, m := range d.Manifests {
		for _, i := range m.Launched {
			if i.Template != "" {
				return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"component %q: launched image %s of the recipes/components/%s/%s entry for operator image %s "+
						"has a template, which nothing resolves for a manifests entry. Remove it",
					name, i.Image, name, bom.DeclaredImagesFile, m.OperatorImage),
					map[string]any{componentContextKey: name})
			}
		}
	}
	return nil
}

// missingDeclaredImages returns the ErrCodeNotFound error for a component in
// declaredRequiredComponents that has no images.yaml.
func missingDeclaredImages(name string) error {
	return errors.NewWithContext(errors.ErrCodeNotFound, fmt.Sprintf(
		"component %q has no recipes/components/%s/%s, which bom.LaunchingComponents requires. Restore it, or, "+
			"if its operator no longer launches images its chart or manifests do not render, remove the component "+
			"from launchingComponents in pkg/bom/declared.go",
		name, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
}

// Patterns templateRead looks for in a template action with its string
// literals emptied. A call reaches a named template or is printf. A method is
// a field named for a method of Helm's Values type. A root field is .Chart or
// .Release of the root data with the field after it. A bare root is . or $
// alone, which passes the root data on whole.
var (
	templateCallPattern = regexp.MustCompile(`(?:^|[^\w.$])(include|template|define|block|printf)\b`)
	valuesMethodPattern = regexp.MustCompile(`\.(?:AsMap|Encode|PathValue|Table|YAML)\b`)
	rootFieldPattern    = regexp.MustCompile(`(?:^|[^\w.$)\]])(\$?\.(?:Chart|Release)\b(?:\.\w+)?)`)
	bareRootPattern     = regexp.MustCompile(`(?:^|[\s(|=,])([.$])(?:$|[\s)|,])`)
)

// rootFieldsFluxRenders holds the reads of the root data that render the same
// as Flux renders a manifest.
var rootFieldsFluxRenders = sets.New("$.Chart.Name", ".Chart.Name", "$.Release.Namespace", ".Release.Namespace",
	"$.Release.Service", ".Release.Service")

// templateRead returns the first thing a template action in data, a manifest,
// uses that Flux can render differently than the local-format deployers, or ""
// when it uses none. That is a call or define of a named template, through
// include, template, define or block, a call of printf, a field named for a
// method of Helm's Values type, such as .AsMap, a read of .Chart or .Release
// other than .Chart.Name, .Release.Namespace and .Release.Service, or the root
// data used whole, as a bare . or $. Flux gives .Values Helm's Values type,
// whose Go type printf can print and whose methods those fields call, where
// the local render gives a plain map. The rule reads the action's text, not
// what it means, so it also refuses a dot that a with or range rebinds and a
// values key named for a method. An action that does not close runs to the end
// of data.
func templateRead(data []byte) string {
	for rest := string(data); ; {
		start := strings.Index(rest, "{{")
		if start < 0 {
			return ""
		}
		action, end := templateAction(rest[start+2:])
		rest = rest[start+2+end:]
		if m := templateCallPattern.FindStringSubmatch(action); m != nil {
			return m[1]
		}
		if m := valuesMethodPattern.FindString(action); m != "" {
			return m
		}
		for _, m := range rootFieldPattern.FindAllStringSubmatch(action, -1) {
			if !rootFieldsFluxRenders.Has(m[1]) {
				return m[1]
			}
		}
		if m := bareRootPattern.FindStringSubmatch(action); m != nil {
			return m[1]
		}
	}
}

// templateAction returns the text of the template action s starts with, up
// to its closing }}, with each comment and the contents of each string
// literal removed, and the length of s it spans, closing braces included. A
// quoted or character literal ends at a newline, where Go's lexer rejects it.
func templateAction(s string) (string, int) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case strings.HasPrefix(s[i:], "}}"):
			return b.String(), i + 2
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return b.String(), len(s)
			}
			i += end + 3
		case c == '"' || c == '\'' || c == '`':
			b.WriteByte(c)
			for i++; i < len(s) && s[i] != c && (c == '`' || s[i] != '\n'); i++ {
				if s[i] == '\\' && c != '`' {
					i++
				}
			}
			if i < len(s) {
				b.WriteByte(s[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), len(s)
}
