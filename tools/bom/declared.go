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

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/deployer"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/componentfiles"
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
//   - an ErrCodeInvalidRequest error when the file is invalid, has operator
//     blocks on a charts entry, belongs to a Kustomize component, has a
//     template on a manifests entry, or has no entry or several entries that
//     apply;
//   - an ErrCodeInvalidRequest error when c's values.yaml sets the enabledBy
//     of a returned image, or of a rendered image of the same charts entry, to
//     a value bom.GateOn refuses;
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
	if c.kind() == kindHelm && d.HasChartOperators() {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q has operator blocks in recipes/components/%s/%s, which make bom-docs does not read yet, "+
				"so it cannot list the images they launch", c.Name, c.Name, bom.DeclaredImagesFile),
			map[string]any{componentContextKey: c.Name})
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
	if c.kind() != kindHelm {
		return launched, nil
	}
	entry, err := d.ChartFor(c.Helm.DefaultRepository, c.effectiveChart(), version)
	if err != nil {
		return nil, err
	}
	if _, _, err = splitGates(repoRoot, c, entry.Rendered); err != nil {
		return nil, err
	}
	return launched, nil
}

// checkGates returns the error of gateOn for the first image in launched that
// has one. When an image in launched has enabledBy, it also returns the errors
// of loadBaseValues.
func checkGates(repoRoot string, c component, launched []bom.DeclaredImage) error {
	var values map[string]any
	for _, i := range launched {
		if i.EnabledBy == nil {
			continue
		}
		if values == nil {
			var err error
			if values, err = loadBaseValues(repoRoot, c.Name); err != nil {
				return err
			}
		}
		// The BOM lists the image and checks its template with the gate on
		// whatever the values hold, so only a value GateOn refuses matters.
		if _, err := gateOn(c, "launched image "+i.Image, i.EnabledBy, values); err != nil {
			return err
		}
	}
	return nil
}

// gateOn reports whether values, c's values.yaml, turns on enabledBy, the gate
// of item. It returns an ErrCodeInvalidRequest error naming item when
// bom.GateOn cannot read the gate from values, such as one they set to a value
// that is not a bool.
func gateOn(c component, item string, enabledBy *string, values map[string]any) (bool, error) {
	on, err := bom.GateOn(enabledBy, values)
	if err != nil {
		return false, errors.WrapWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q: the enabledBy of %s in recipes/components/%s/%s cannot be read from recipes/%s",
			c.Name, item, c.Name, bom.DeclaredImagesFile, recipe.BaseValuesFile(c.Name)),
			err, map[string]any{componentContextKey: c.Name})
	}
	return on, nil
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
// ctx ends or a render times out. It also returns the errors of loadBaseValues
// and pkgcomponent.ApplyTypedOverrides.
func verifyTemplates(ctx context.Context, repoRoot string, c component, r helm.Renderer,
	declared []bom.DeclaredImage, chartRender []byte, manifests map[string][]byte) error {

	byGate := map[string][]bom.DeclaredImage{}
	for _, d := range declared {
		if d.Template == "" {
			continue
		}
		gate := ptr.Deref(d.EnabledBy, "")
		byGate[gate] = append(byGate[gate], d)
	}
	for _, gate := range slices.Sorted(maps.Keys(byGate)) {
		templated := byGate[gate]
		render := chartRender
		if gate != "" {
			images := make([]string, 0, len(templated))
			for _, d := range templated {
				images = append(images, d.Image)
			}
			var err error
			if render, err = gatedRender(ctx, repoRoot, c, r, gate, true, images); err != nil {
				return err
			}
		}
		if err := checkTemplates(repoRoot, c, templated, render, manifests, gate); err != nil {
			return err
		}
	}
	return nil
}

// gatedRender returns the chart r renders for c with gate set to on over c's
// values.yaml. It returns an ErrCodeInvalidRequest error naming gate and
// images, those gate turns on, when the chart does not render that way, and an
// ErrCodeTimeout or ErrCodeCanceled error naming c and gate when ctx ends or
// the render times out. It also returns the errors of
// pkgcomponent.ApplyTypedOverrides.
func gatedRender(ctx context.Context, repoRoot string, c component, r helm.Renderer, gate string, on bool,
	images []string) ([]byte, error) {

	values := map[string]any{}
	if err := pkgcomponent.ApplyTypedOverrides(values, map[string]any{gate: on}); err != nil {
		return nil, err
	}
	in, warnings := helmChartInput(repoRoot, c, values)
	out, err := r.Render(ctx, in)
	state := gateState(gate, on)
	msg := fmt.Sprintf("component %q: render with %s", c.Name, state)
	switch {
	case ctx.Err() != nil:
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, msg)
	case stderrors.Is(err, errors.New(errors.ErrCodeTimeout, "")):
		return nil, errors.Wrap(errors.ErrCodeTimeout, msg, err)
	case err != nil:
		warnings = append(warnings, err.Error())
	}
	if len(warnings) == 0 {
		return out, nil
	}
	return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q: chart version %s does not render with %s, the enabledBy of %s in recipes/components/%s/%s: %s",
		c.Name, c.Helm.DefaultVersion, state, strings.Join(images, ", "), c.Name, bom.DeclaredImagesFile,
		strings.Join(warnings, "; ")), map[string]any{componentContextKey: c.Name})
}

// gateState names gate and the state on gives it, such as "agent.enabled on",
// for an error message.
func gateState(gate string, on bool) string {
	if on {
		return gate + " on"
	}
	return gate + " off"
}

// renderCache is a helm.Renderer that renders one chart once for each set of
// inline values, so the checks that need the chart with one gate on share a
// render. It tells inputs apart by their Values alone, and is not safe for
// concurrent use.
type renderCache struct {
	helm.Renderer
	renders map[string][]byte
}

func (r *renderCache) Render(ctx context.Context, in helm.ChartInput) ([]byte, error) {
	key := fmt.Sprintf("%#v", in.Values) // fmt sorts map keys
	if out, ok := r.renders[key]; ok {
		return out, nil
	}
	out, err := r.Renderer.Render(ctx, in)
	if err != nil {
		return nil, err
	}
	r.renders[key] = out
	return out, nil
}

// checkTemplates checks that each image in templated resolves to its image in
// chartRender plus manifests, the contents of c's manifests keyed by path, each
// rendered with c's values.yaml and gate on as the local-format deployers
// render it. gate is empty for images with no enabledBy. It returns an
// ErrCodeInvalidRequest error naming every manifest that does not render. When
// they all render, the error carries the decode error of a render that is not
// YAML, or names every image that does not resolve to its image or that reads a
// value from a manifest. It also returns the errors of loadBaseValues and
// pkgcomponent.ApplyTypedOverrides.
func checkTemplates(repoRoot string, c component, templated []bom.DeclaredImage, chartRender []byte,
	manifests map[string][]byte, gate string) error {

	renders := [][]byte{chartRender}
	var problems []string
	if len(manifests) > 0 {
		input, err := manifestRenderInput(repoRoot, c)
		if err != nil {
			return err
		}
		if err = pkgcomponent.ApplyTypedOverrides(input.Values, bom.GateValues(&gate)); err != nil {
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

// loadBaseValues returns the named component's values.yaml under repoRoot as
// recipe.ParseValuesFile reads it, or an empty map when it has none. It
// returns an ErrCodeInvalidRequest error when the file does not parse, and an
// ErrCodeInternal error when the recipes directory cannot be opened.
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
	values, err := recipe.ParseValuesFile(rel, data)
	if err != nil {
		// err itself reports ErrCodeInternal, and a file that does not parse is invalid input.
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse "+rel, stderrors.Unwrap(err))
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
// local-format deployers render it, as componentfiles.ContainerImages returns them, with
// no Flux check, since files need not form any chart Flux packages. It also
// returns the errors of loadBaseValues and componentfiles.ContainerImages.
func manifestContainerImages(repoRoot string, c component, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	input, err := manifestRenderInput(repoRoot, c)
	if err != nil {
		return nil, err
	}
	return componentfiles.ContainerImages(c.Name, input, files, nil, nil)
}

// manifestTemplate returns an ErrCodeInvalidRequest error naming the first
// launched image of a manifests entry in d, the images.yaml of the named
// component, that bom.DeclaredImages.TemplatedManifestImage finds.
func manifestTemplate(name string, d *bom.DeclaredImages) error {
	image, operatorImage, ok := d.TemplatedManifestImage()
	if !ok {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q: launched image %s of the recipes/components/%s/%s entry for operator image %s "+
			"has a template, which nothing resolves for a manifests entry. Remove it",
		name, image, name, bom.DeclaredImagesFile, operatorImage),
		map[string]any{componentContextKey: name})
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
