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
	"text/template/parse"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/kustomize/api/provider"
	"sigs.k8s.io/kustomize/api/resmap"
	sigsyaml "sigs.k8s.io/yaml"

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
//     Kustomize component, has an image with enabledBy or a template on a
//     manifests entry, or has no entry or several entries that apply;
//   - an ErrCodeInternal error when the recipes directory cannot be opened;
//   - the errors of manifestImages.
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
	if err = declaredEnabledBy(c.Name, d); err != nil {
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
	return d.LaunchedFor(bom.DeployedComponent{
		Type:           c.kind(),
		Repository:     c.Helm.DefaultRepository,
		Chart:          c.effectiveChart(),
		Version:        version,
		ManifestImages: images,
	})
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
		input, err := manifestRenderInput(repoRoot, c)
		if err != nil {
			return err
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

// declaredEnabledBy returns the ErrCodeInvalidRequest error for d, the
// images.yaml of the named component, when bom.DeclaredImages.GatedImage
// finds an image with enabledBy, and nil otherwise.
func declaredEnabledBy(name string, d *bom.DeclaredImages) error {
	image, ok := d.GatedImage()
	if !ok {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q gates image %s with enabledBy in recipes/components/%s/%s, which neither make "+
			"bom-docs nor TestDeclaredImagesAnchored reads yet", name, image, name, bom.DeclaredImagesFile),
		map[string]any{componentContextKey: name})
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
//   - a file reads .Chart other than .Chart.Name, since Flux sets the rest to
//     the AICR release, uses .Release as a whole, which Helm fills with
//     fields no render here has, or uses the template's root data as a value;
//   - a file does not render or decode, or its render still holds a template
//     directive, which the local-format deployers render again at install;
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
	// Each render set is checked by itself, since the local-format deployers
	// render every file alone and Flux renders each chart alone.
	type renderSet struct {
		files         map[string][]byte
		fileTemplates sets.Set[string]
	}
	var renderSets []renderSet
	for _, p := range slices.Sorted(maps.Keys(files)) {
		renderSets = append(renderSets, renderSet{map[string][]byte{p: files[p]}, sets.New(manifest.RenderTemplateName)})
	}
	for _, chart := range []struct {
		paths sets.Set[string]
		name  string
	}{{primary, name}, {pre, name + "-pre"}} {
		if chart.paths.Len() == 0 {
			continue
		}
		set := renderSet{map[string][]byte{}, sets.New[string]()}
		for p := range chart.paths {
			set.files[p] = files[p]
			set.fileTemplates.Insert(fluxTemplateName(chart.name, p))
		}
		renderSets = append(renderSets, set)
	}
	for _, set := range renderSets {
		if p, read := chartRead(set.files, set.fileTemplates); read != "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: %s reads %s, which "+
				"Flux renders differently, since only .Chart.Name, .Release.Namespace and .Release.Service "+
				"render the same, so a component with manifests entries cannot read it", name, p, read))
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
// local holds for its path, read as Flux applies them.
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
			applied, err := fluxPostRender(p, stripNoValue(r))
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
// render as yaml.v3 re-encodes it, which Helm then reads. It returns an
// ErrCodeInvalidRequest error naming p when the render still holds a template
// directive, which the local-format deployers render again at install, or
// does not decode.
func renderedContainerImages(p string, rendered []byte) ([]string, error) {
	rendered = stripNoValue(rendered)
	directive := errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s renders a template directive, which "+
		"the local-format deployers render again at install, so its container images cannot be known", p))
	if bytes.Contains(rendered, []byte("{{")) {
		return nil, directive
	}
	// The re-encoding turns an escape such as \u007b back into the brace it
	// stands for.
	reencoded, err := reencodeYAML(rendered)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "extract container images from "+p, err)
	}
	if bytes.Contains(reencoded, []byte("{{")) {
		return nil, directive
	}
	return containerImages(p, reencoded)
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

// reencodeYAML returns the documents of data as yaml.v3 encodes them.
func reencodeYAML(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	var enc *yaml.Encoder
	err := bom.EachYAMLDocument(data, func(doc *yaml.Node) error {
		if enc == nil {
			enc = yaml.NewEncoder(&buf)
		}
		if encErr := enc.Encode(doc); encErr != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "encode YAML", encErr)
		}
		return nil
	})
	if err != nil || enc == nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode YAML", err)
	}
	return buf.Bytes(), nil
}

// chartRead returns the first file of files, keyed by path, that reads .Chart
// other than .Chart.Name, or .Release as a whole, and the read as the template
// spells it, or "" for both when none does. The root data is $, and dot
// outside the body of a with or range, in each file's body and in each named
// template the root data reaches. That is one named in fileTemplates, the
// names a render runs files as, whose define replaces a file's body, a
// template no call names, which Helm can run as a file, and one a call passes
// the root data, from any file. A call is a template action or an include, and
// an include whose name is not a string literal can call any named template.
// A read is a field such as .Chart.Version of the root data, parenthesized or
// not, or the root data itself used as a value, since index can read it, a
// print shows it and a variable keeps it. So only $ can hold the root data in a variable, and a
// field of any other variable, or of a template that only gets other data, is
// a values read. A file that does not parse is skipped, and the render then
// reports it.
func chartRead(files map[string][]byte, fileTemplates sets.Set[string]) (string, string) {
	type tree struct {
		path string
		t    *parse.Tree
		body bool
	}
	var trees []tree
	for _, p := range slices.Sorted(maps.Keys(files)) {
		set := map[string]*parse.Tree{}
		body := parse.New(manifest.RenderTemplateName)
		body.Mode = parse.SkipFuncCheck
		if _, err := body.Parse(string(files[p]), "", "", set); err != nil {
			continue
		}
		trees = append(trees, tree{path: p, t: body, body: true})
		for _, name := range slices.Sorted(maps.Keys(set)) {
			if set[name] != body {
				trees = append(trees, tree{path: p, t: set[name]})
			}
		}
	}
	called := sets.New[string]()
	for _, tr := range trees {
		walkTemplateCalls(tr.t.Root, false, func(name string, _ bool) {
			if name != "" {
				called.Insert(name)
			}
		})
	}
	reached := map[*parse.Tree]bool{}
	for _, tr := range trees {
		if tr.body || !called.Has(tr.t.Name) || fileTemplates.Has(tr.t.Name) {
			reached[tr.t] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, tr := range trees {
			if !reached[tr.t] {
				continue
			}
			walkTemplateCalls(tr.t.Root, true, func(name string, rootData bool) {
				if !rootData {
					return
				}
				for _, callee := range trees {
					if (name == "" || callee.t.Name == name) && !reached[callee.t] {
						reached[callee.t] = true
						changed = true
					}
				}
			})
		}
	}
	for _, tr := range trees {
		if !reached[tr.t] {
			continue
		}
		if read := chartReadIn(tr.t.Root, true); read != "" {
			return tr.path, read
		}
	}
	return "", ""
}

// walkTemplateCalls calls visit with the name of the named template each
// template action and include call under n runs, and whether the call passes
// it the root data, where root reports whether dot is the root data for n.
// The name is "" for an include whose name is not a string literal, which can
// run any named template. An include fed by a pipeline gets the output of the
// command before it, which counts as the root data.
func walkTemplateCalls(n parse.Node, root bool, visit func(name string, rootData bool)) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			walkTemplateCalls(c, root, visit)
		}
	case *parse.ActionNode:
		walkTemplateCalls(n.Pipe, root, visit)
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, c := range n.Cmds {
			walkTemplateCalls(c, root, visit)
		}
	case *parse.CommandNode:
		if name, data, ok := includeCall(n); ok {
			visit(name, data == nil || isRootData(data, root))
		}
		for _, a := range n.Args {
			walkTemplateCalls(a, root, visit)
		}
	case *parse.ChainNode:
		walkTemplateCalls(n.Node, root, visit)
	case *parse.IfNode:
		walkTemplateCalls(n.Pipe, root, visit)
		walkTemplateCalls(n.List, root, visit)
		walkTemplateCalls(n.ElseList, root, visit)
	case *parse.RangeNode:
		walkTemplateCalls(n.Pipe, root, visit)
		walkTemplateCalls(n.List, false, visit)
		walkTemplateCalls(n.ElseList, root, visit)
	case *parse.WithNode:
		walkTemplateCalls(n.Pipe, root, visit)
		walkTemplateCalls(n.List, false, visit)
		walkTemplateCalls(n.ElseList, root, visit)
	case *parse.TemplateNode:
		visit(n.Name, n.Pipe != nil && isRootData(n.Pipe, root))
		walkTemplateCalls(n.Pipe, root, visit)
	}
}

// includeCall reports whether n calls include, and returns the name it
// includes, "" when that is not a string literal, and the data it passes, nil
// when a pipeline feeds it.
func includeCall(n *parse.CommandNode) (string, parse.Node, bool) {
	if len(n.Args) < 2 || len(n.Args) > 3 {
		return "", nil, false
	}
	if id, ok := n.Args[0].(*parse.IdentifierNode); !ok || id.Ident != "include" {
		return "", nil, false
	}
	var name string
	if s, ok := n.Args[1].(*parse.StringNode); ok {
		name = s.Text
	}
	if len(n.Args) == 2 {
		return name, nil, true
	}
	return name, n.Args[2], true
}

// readsChart reports whether a field chain starting at the root data reads
// .Chart other than .Chart.Name, or .Release as a whole, which Helm fills with
// fields no render here has.
func readsChart(ident []string) bool {
	switch {
	case len(ident) == 0:
		return false
	case ident[0] == "Chart":
		return len(ident) == 1 || ident[1] != "Name"
	case ident[0] == "Release":
		return len(ident) == 1
	}
	return false
}

// chartReadIn returns the first read chartRead looks for in the tree under n.
// root reports whether dot there is the template's root data.
func chartReadIn(n parse.Node, root bool) string {
	switch n := n.(type) {
	case *parse.FieldNode:
		if root && readsChart(n.Ident) {
			return "." + strings.Join(n.Ident, ".")
		}
	case *parse.VariableNode:
		if len(n.Ident) == 1 && n.Ident[0] == "$" {
			return "$"
		}
		if n.Ident[0] == "$" && readsChart(n.Ident[1:]) {
			return strings.Join(n.Ident, ".")
		}
	case *parse.DotNode:
		if root {
			return "."
		}
	case *parse.ChainNode:
		if !isRootData(n.Node, root) {
			return chartReadIn(n.Node, root)
		}
		if readsChart(n.Field) {
			return "(" + n.Node.String() + ")." + strings.Join(n.Field, ".")
		}
	case *parse.ListNode:
		if n == nil {
			return ""
		}
		for _, c := range n.Nodes {
			if read := chartReadIn(c, root); read != "" {
				return read
			}
		}
	case *parse.ActionNode:
		return chartReadIn(n.Pipe, root)
	case *parse.PipeNode:
		if n == nil {
			return ""
		}
		for _, c := range n.Cmds {
			if read := chartReadIn(c, root); read != "" {
				return read
			}
		}
	case *parse.CommandNode:
		args := n.Args
		if _, data, ok := includeCall(n); ok && data != nil && isRootData(data, root) {
			args = args[:len(args)-1]
		}
		for _, a := range args {
			if read := chartReadIn(a, root); read != "" {
				return read
			}
		}
	case *parse.IfNode:
		return firstChartRead(root, root, n.Pipe, n.List, n.ElseList)
	case *parse.RangeNode:
		return firstChartRead(root, false, n.Pipe, n.List, n.ElseList)
	case *parse.WithNode:
		return firstChartRead(root, false, n.Pipe, n.List, n.ElseList)
	case *parse.TemplateNode:
		if n.Pipe != nil && isRootData(n.Pipe, root) {
			return ""
		}
		return chartReadIn(n.Pipe, root)
	}
	return ""
}

// isRootData reports whether n is the template's root data, $ or dot where
// root reports that dot is the root, alone or parenthesized.
func isRootData(n parse.Node, root bool) bool {
	switch n := n.(type) {
	case *parse.DotNode:
		return root
	case *parse.VariableNode:
		return len(n.Ident) == 1 && n.Ident[0] == "$"
	case *parse.PipeNode:
		return len(n.Decl) == 0 && len(n.Cmds) == 1 && len(n.Cmds[0].Args) == 1 &&
			isRootData(n.Cmds[0].Args[0], root)
	}
	return false
}

// firstChartRead returns the first read chartReadIn finds in a branch's
// pipeline and else list, where dot is the root when root is true, and in its
// list, where dot is the root when listRoot is true.
func firstChartRead(root, listRoot bool, pipe *parse.PipeNode, list, elseList *parse.ListNode) string {
	if read := chartReadIn(pipe, root); read != "" {
		return read
	}
	if read := chartReadIn(list, listRoot); read != "" {
		return read
	}
	return chartReadIn(elseList, root)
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
