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
//   - arg FLAG is the value of FLAG, as --flag=value or --flag value, in the
//     command or args of any container.
//   - imageTag CONTAINER is the tag of the image of the containers named
//     CONTAINER.
type RenderedContainers struct {
	containers []renderedContainer
}

type renderedContainer struct {
	name  string
	image string
	// env maps each variable to its literal value. A variable set by
	// valueFrom maps to nil, since a render cannot show its value.
	env  map[string]*string
	args []string
}

// IndexRenderedContainers returns the containers and init containers of every
// pod spec in the YAML documents of docs, wherever the object nests it. Helm
// template actions left in a document are stripped first, as
// ExtractImageSetFromYAML does.
func IndexRenderedContainers(docs ...[]byte) (*RenderedContainers, error) {
	rc := &RenderedContainers{}
	for _, data := range docs {
		err := EachYAMLDocument(stripHelmTemplates(data), func(doc *yaml.Node) error {
			rc.walk(doc)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return rc, nil
}

// walk indexes the containers under n. It reads yaml.Node scalars, not
// decoded values, so an unquoted tag such as 1.10 keeps its text.
func (rc *RenderedContainers) walk(n *yaml.Node) {
	if n.Kind == yaml.MappingNode {
		for _, key := range []string{"containers", "initContainers"} {
			if list := mappingValue(n, key); list != nil && list.Kind == yaml.SequenceNode {
				for _, c := range list.Content {
					if c = dealias(c); c.Kind == yaml.MappingNode {
						rc.add(c)
					}
				}
			}
		}
	}
	for _, child := range n.Content {
		rc.walk(child)
	}
}

func (rc *RenderedContainers) add(m *yaml.Node) {
	name := mappingScalar(m, "name")
	if name == "" {
		return
	}
	c := renderedContainer{name: name, image: mappingScalar(m, "image"), env: map[string]*string{}}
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
			if v != nil && v.Kind == yaml.ScalarNode && v.Tag != yamlNullTag {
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
				"container %s sets env %s by valueFrom, which the render does not show", c.name, name))
		}
		values = append(values, *v)
	}
	return single(values, scoped("env "+name, container))
}

func (rc *RenderedContainers) argValue(flag string) (string, error) {
	var values []string
	for _, c := range rc.containers {
		for i, a := range c.args {
			switch {
			case strings.HasPrefix(a, flag+"="):
				values = append(values, strings.TrimPrefix(a, flag+"="))
			case a == flag && i+1 < len(c.args):
				values = append(values, c.args[i+1])
			}
		}
	}
	return single(values, "flag "+flag)
}

func (rc *RenderedContainers) imageTag(container string) (string, error) {
	var values []string
	for _, c := range rc.containers {
		if c.name != container {
			continue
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
