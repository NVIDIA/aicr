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

package bom

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"text/template"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
)

// RenderedContainers indexes the containers of rendered Kubernetes objects,
// for resolving the Template of a DeclaredImage. A Template may call these
// functions, each of which fails unless the render gives exactly one distinct
// value:
//   - env NAME is the value of env var NAME on any container.
//   - containerEnv CONTAINER NAME scopes env to containers named CONTAINER.
//   - arg FLAG is the value of FLAG, written with its dashes, as FLAG=value
//     or FLAG value in the command or args of any container.
//   - imageTag CONTAINER is the tag of the image of the containers named
//     CONTAINER.
type RenderedContainers struct {
	containers []renderedContainer
}

type renderedContainer struct {
	name  string
	image string
	// env maps each variable to its literal value. A variable set by
	// valueFrom, by an unrendered Helm action or block, or with no value maps
	// to nil, since the render does not show its value.
	env  map[string]*string
	args []string
	// gatedArgs holds the indexes in args of arguments inside a Helm block.
	gatedArgs []int
}

// IndexRenderedContainers returns the containers and init containers of every
// pod spec in the YAML documents of docs, wherever the object nests it. Helm
// template actions left in a document are stripped first, as
// ExtractImageSetFromYAML does. A Template function that reads a value an
// action set, or a value inside an if, with, range, define or block block,
// fails, since the render may leave that value out or replace it.
func IndexRenderedContainers(docs ...[]byte) (*RenderedContainers, error) {
	rc := &RenderedContainers{}
	for _, data := range docs {
		gated := helmBlockLines(data)
		err := EachYAMLDocument(stripHelmTemplates(data), func(doc *yaml.Node) error {
			rc.walk(doc, gated)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return rc, nil
}

// helmBlockLines returns the 1-based numbers of the lines of data inside a
// Helm if, with, range, define or block block. stripHelmTemplates keeps every
// line, so they match the yaml.Node lines of its output.
func helmBlockLines(data []byte) map[int]bool {
	lines := map[int]bool{}
	depth := 0
	for i, l := range bytes.Split(data, []byte("\n")) {
		for _, action := range helmTemplateRE.FindAll(l, -1) {
			fields := strings.Fields(strings.Trim(string(action), "{}-"))
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "if", "with", "range", "define", "block":
				depth++
			case "end":
				depth = max(depth-1, 0)
			}
		}
		if depth > 0 {
			lines[i+1] = true
		}
	}
	return lines
}

// walk indexes the containers under n. It reads yaml.Node scalars, not
// decoded values, so an unquoted tag such as 1.10 keeps its text.
func (rc *RenderedContainers) walk(n *yaml.Node, gated map[int]bool) {
	if n.Kind == yaml.MappingNode {
		for _, key := range []string{"containers", "initContainers"} {
			if list := mappingValue(n, key); list != nil && list.Kind == yaml.SequenceNode {
				for _, c := range list.Content {
					if c = dealias(c); c.Kind == yaml.MappingNode {
						rc.add(c, gated)
					}
				}
			}
		}
	}
	for _, child := range n.Content {
		rc.walk(child, gated)
	}
}

// add indexes container m. An image or env value on a gated line is recorded
// as unrendered, and an argument on one in gatedArgs.
func (rc *RenderedContainers) add(m *yaml.Node, gated map[int]bool) {
	name := mappingScalar(m, "name")
	if name == "" {
		return
	}
	scalar := func(n *yaml.Node) string {
		if gated[n.Line] {
			return helmTemplatePlaceholder
		}
		return n.Value
	}
	c := renderedContainer{name: name, env: map[string]*string{}}
	if img := mappingValue(m, "image"); img != nil && img.Kind == yaml.ScalarNode {
		c.image = scalar(img)
	}
	if envs := mappingValue(m, "env"); envs != nil && envs.Kind == yaml.SequenceNode {
		for _, e := range envs.Content {
			if e = dealias(e); e.Kind != yaml.MappingNode {
				continue
			}
			key := mappingScalar(e, "name")
			if key == "" {
				continue
			}
			v := mappingValue(e, "value")
			if v != nil && v.Kind == yaml.ScalarNode && v.Tag != yamlNullTag && !unrendered(scalar(v)) {
				s := v.Value
				c.env[key] = &s
			} else {
				c.env[key] = nil
			}
		}
	}
	for _, key := range []string{"command", "args"} {
		if list := mappingValue(m, key); list != nil && list.Kind == yaml.SequenceNode {
			for _, a := range list.Content {
				if a = dealias(a); a.Kind == yaml.ScalarNode {
					if gated[a.Line] {
						c.gatedArgs = append(c.gatedArgs, len(c.args))
					}
					c.args = append(c.args, a.Value)
				}
			}
		}
	}
	rc.containers = append(rc.containers, c)
}

// templateFuncs returns the Template functions RenderedContainers documents,
// bound to rc.
func templateFuncs(rc *RenderedContainers) template.FuncMap {
	return template.FuncMap{
		"env": func(name string) (string, error) {
			return rc.envValue("", name)
		},
		"containerEnv": func(container, name string) (string, error) {
			return rc.envValue(container, name)
		},
		"arg":      rc.argValue,
		"imageTag": rc.imageTag,
	}
}

// withDefaultTag returns ref with :latest appended when it parses with
// neither a tag nor a digest, the reference a container runtime pulls. It
// keeps ref's own text, since the result is compared with a declared image
// as written.
func withDefaultTag(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil || !reference.IsNameOnly(named) {
		return ref
	}
	return ref + ":latest"
}

func (rc *RenderedContainers) envValue(container, name string) (string, error) {
	var values []string
	for _, c := range rc.containers {
		if container != "" && c.name != container {
			continue
		}
		v, ok := c.env[name]
		if !ok {
			continue
		}
		if v == nil {
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"container %s sets env %s by valueFrom, a Helm action or no value, which the render does not show",
				c.name, name))
		}
		values = append(values, *v)
	}
	return single(values, scoped("env "+name, container))
}

func (rc *RenderedContainers) argValue(flag string) (string, error) {
	var (
		values []string
		gated  bool
	)
	for _, c := range rc.containers {
		for i, a := range c.args {
			switch {
			case strings.HasPrefix(a, flag+"="):
				values = append(values, strings.TrimPrefix(a, flag+"="))
				gated = gated || slices.Contains(c.gatedArgs, i)
			case a == flag && i+1 < len(c.args):
				values = append(values, c.args[i+1])
				gated = gated || slices.Contains(c.gatedArgs, i) || slices.Contains(c.gatedArgs, i+1)
			}
		}
	}
	if gated || slices.ContainsFunc(values, unrendered) {
		return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the render sets flag %s by a Helm action it does not resolve", flag))
	}
	return single(values, "flag "+flag)
}

func (rc *RenderedContainers) imageTag(container string) (string, error) {
	var values []string
	for _, c := range rc.containers {
		if c.name != container {
			continue
		}
		if unrendered(c.image) {
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"container %s sets its image by a Helm action the render does not resolve", container))
		}
		named, err := reference.ParseNormalizedNamed(c.image)
		if err != nil {
			return "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("container %s image %q", container, c.image), err)
		}
		tagged, ok := named.(reference.Tagged)
		if !ok {
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("container %s image %q has no tag", container, c.image))
		}
		values = append(values, tagged.Tag())
	}
	return single(values, "image of container "+container)
}

// unrendered reports whether s holds a Helm action IndexRenderedContainers
// stripped.
func unrendered(s string) bool {
	return strings.Contains(s, helmTemplatePlaceholder)
}

func scoped(what, container string) string {
	if container == "" {
		return what
	}
	return what + " of container " + container
}

// single returns the one distinct value in values.
func single(values []string, what string) (string, error) {
	slices.Sort(values)
	values = slices.Compact(values)
	switch len(values) {
	case 0:
		return "", errors.New(errors.ErrCodeInvalidRequest, "the render sets no "+what)
	case 1:
		return values[0], nil
	}
	return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("the render sets %s to %d values %q", what, len(values), values))
}

// parseTemplate parses text with the Template functions, bound to rc when it
// is non-nil.
func parseTemplate(text string, rc *RenderedContainers) (*template.Template, error) {
	if rc == nil {
		rc = &RenderedContainers{}
	}
	return template.New("image").Option("missingkey=error").Funcs(templateFuncs(rc)).Parse(text)
}

// Resolve returns the reference the image has in the render rc indexes. An
// image with no Template is its Image. A Template that yields a reference
// with neither a tag nor a digest resolves to it tagged latest, as a node
// pulls it. A Template that fails, or that yields an invalid reference,
// returns an ErrCodeInvalidRequest error.
func (i DeclaredImage) Resolve(rc *RenderedContainers) (string, error) {
	if i.Template == "" {
		return i.Image, nil
	}
	t, err := parseTemplate(i.Template, rc)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "parse template of "+i.Image, err)
	}
	var out strings.Builder
	if err := t.Execute(&out, nil); err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "resolve template of "+i.Image, err)
	}
	ref := withDefaultTag(out.String())
	if err := validImageRef(ref); err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("template of %s yields %q", i.Image, ref), err)
	}
	return ref, nil
}
