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

package componentfiles

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/kustomize/api/provider"
	"sigs.k8s.io/kustomize/api/resmap"
	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
)

// ContainerImages returns the container images of files, the contents of
// the named component's manifests keyed by path, each rendered with input as
// the local-format deployers render it, as bom.ExtractContainerImagesFromYAML
// returns them. Only a container image the render runs is evidence of the
// operator a manifests entry keys on, so an image in a branch the values turn
// off does not count, and one a value supplies does.
//
// primary and pre, when non-empty, name the manifests and pre-manifests of one
// deployment, which are also rendered as Flux renders them, each set as one
// chart, <name> and <name>-pre, in the deployment's namespace, with the
// component key under .Values set to an empty map when input has no values.
//
// It returns an ErrCodeInvalidRequest error when:
//   - a key of files is not a clean relative path, or primary or pre names a
//     path that is not a key of files;
//   - a template action in a file calls or defines a named template, calls
//     printf, names a field for a method of Helm's Values type, reads .Chart or
//     .Release data that Flux renders differently, or uses the root data whole;
//   - a file does not render or decode, or its render still holds a template
//     directive, which the local-format deployers render again at install;
//   - a file's render mentions helm.sh/hook;
//   - primary or pre is non-empty and input's values do not read as JSON, as
//     helm-controller reads them;
//   - primary or pre is non-empty and input names no namespace, since Flux then
//     installs in the namespace of its HelmRelease, which only the bundle sets;
//   - a file in primary or pre renders other container images as Flux renders
//     it, so Flux would run another operator, or does not post-render or
//     decode that way.
func ContainerImages(name string, input manifest.RenderInput, files map[string][]byte,
	primary, pre sets.Set[string]) ([]string, error) {

	if input.Namespace == "" && primary.Len()+pre.Len() > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: a deployment of its "+
			"manifests names no namespace, so Flux installs it in the namespace of its HelmRelease, which "+
			"aicr bundle --flux-namespace sets, and a template could pick another operator image there. Set "+
			"the registry entry's defaultNamespace or the leaf recipe's namespace", name))
	}
	if missing := sets.List(primary.Union(pre).Difference(sets.KeySet(files))); len(missing) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: a deployment of "+
			"its manifests names %s, which is not among its manifest files", name, missing[0]))
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if !fs.ValidPath(p) {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("component %q: manifest path %s "+
				"is not a clean relative path", name, p))
		}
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
		rendered, err := RenderManifest(p, files[p], input)
		if err != nil {
			return nil, err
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
	input.SprigNindent = true
	input.HelmToYaml = true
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

// renderedContainerImages returns the container images of rendered, the
// manifest at p as RenderManifest returns it, as the local-format deployers
// apply it. They write the render as localformat.NormalizeYAMLDocs re-encodes
// it, less any sync-phase hook annotations, and Helm then reads it. It returns
// an ErrCodeInvalidRequest error naming p when the render still holds a
// template directive, which the local-format deployers render again at install,
// and the errors hookMention and containerImages return.
func renderedContainerImages(p string, rendered []byte) ([]string, error) {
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
