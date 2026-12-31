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
	stderrors "errors"
	"fmt"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/errors"
)

// RenderedContainers indexes the containers of rendered Kubernetes objects,
// for looking up their images and for resolving the Template of a
// DeclaredImage. A Template may call these functions. Each fails when the
// render gives more than one distinct value, and each but envOr fails when it
// gives none:
//   - env NAME is the value of env var NAME on any container.
//   - envOr NAME FALLBACK is env NAME, except that it is FALLBACK when no
//     container sets NAME. With no container setting NAME, it fails when a
//     container takes env vars from envFrom, which can set NAME.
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
	// valueFrom or with no value maps to nil, since the render does not show
	// its value. A name set twice keeps the last entry, as the kubelet does.
	env map[string]*string
	// envFrom reports whether the container takes env vars from envFrom,
	// whose names the render does not show.
	envFrom bool
	args    []string
}

// IndexRenderedContainers returns the containers and init containers of every
// pod spec in the YAML documents of docs, wherever the object nests it. The
// documents must be rendered, since a Helm action left in one reads as text.
// It returns an ErrCodeInvalidRequest error for a document that does not
// decode.
func IndexRenderedContainers(docs ...[]byte) (*RenderedContainers, error) {
	rc := &RenderedContainers{}
	for _, data := range docs {
		err := EachYAMLDocument(data, func(doc *yaml.Node) error {
			rc.walk(doc)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return rc, nil
}

// Images returns the distinct images, sorted and as written, of the containers
// named container. It leaves out a container that has no image.
func (rc *RenderedContainers) Images(container string) []string {
	images := sets.New[string]()
	for _, c := range rc.containers {
		if c.name == container && c.image != "" {
			images.Insert(c.image)
		}
	}
	return sets.List(images)
}

// walk indexes the containers under n. It reads yaml.Node scalars, not
// decoded values, so an unquoted tag such as 1.10 keeps its text.
func (rc *RenderedContainers) walk(n *yaml.Node) {
	if n.Kind == yaml.MappingNode {
		for _, key := range []string{"containers", "initContainers"} {
			if list := lookup(n, key); list != nil && list.Kind == yaml.SequenceNode {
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

// lookup returns the value node of key in mapping n, following aliases and
// YAML merge keys, or nil. A key n sets itself wins over a merged one, and an
// earlier merged mapping wins over a later one.
func lookup(n *yaml.Node, key string) *yaml.Node {
	return lookupMerged(n, key, nil)
}

// lookupMerged is lookup with the mappings whose merges it has already
// followed in seen. yaml.v3 does not reject a merge cycle when it decodes into
// a yaml.Node, so a mapping is followed once, which also bounds a chain of
// repeated merges.
func lookupMerged(n *yaml.Node, key string, seen map[*yaml.Node]bool) *yaml.Node {
	if v := mappingValue(n, key); v != nil {
		return v
	}
	merged := mappingValue(n, "<<")
	if merged == nil {
		return nil
	}
	if seen == nil {
		seen = map[*yaml.Node]bool{}
	}
	seen[n] = true
	sources := []*yaml.Node{merged}
	if merged.Kind == yaml.SequenceNode {
		sources = merged.Content
	}
	for _, s := range sources {
		if s = dealias(s); s.Kind == yaml.MappingNode && !seen[s] {
			if v := lookupMerged(s, key, seen); v != nil {
				return v
			}
		}
	}
	return nil
}

// lookupScalar returns the trimmed scalar value lookup finds for key in
// mapping n, or "".
func lookupScalar(n *yaml.Node, key string) string {
	if v := lookup(n, key); v != nil && v.Kind == yaml.ScalarNode {
		return strings.TrimSpace(scalarText(v))
	}
	return ""
}

// scalarText returns the text of scalar n, or "" for a YAML null, which
// Kubernetes decodes into an empty string.
func scalarText(n *yaml.Node) string {
	if n.Tag == yamlNullTag {
		return ""
	}
	return n.Value
}

// add indexes container m.
func (rc *RenderedContainers) add(m *yaml.Node) {
	name := lookupScalar(m, "name")
	if name == "" {
		return
	}
	c := renderedContainer{name: name, env: map[string]*string{}}
	if img := lookup(m, "image"); img != nil && img.Kind == yaml.ScalarNode {
		c.image = scalarText(img)
	}
	if envs := lookup(m, "env"); envs != nil && envs.Kind == yaml.SequenceNode {
		for _, e := range envs.Content {
			if e = dealias(e); e.Kind != yaml.MappingNode {
				continue
			}
			if key := lookupScalar(e, "name"); key != "" {
				c.env[key] = literalValue(e)
			}
		}
	}
	if from := lookup(m, "envFrom"); from != nil && from.Kind == yaml.SequenceNode && len(from.Content) > 0 {
		c.envFrom = true
	}
	for _, key := range []string{"command", "args"} {
		if list := lookup(m, key); list != nil && list.Kind == yaml.SequenceNode {
			for _, a := range list.Content {
				if a = dealias(a); a.Kind == yaml.ScalarNode {
					c.args = append(c.args, scalarText(a))
				}
			}
		}
	}
	rc.containers = append(rc.containers, c)
}

// literalValue returns the value env entry e sets, or nil when it sets no
// value or sets valueFrom.
func literalValue(e *yaml.Node) *string {
	v, from := lookup(e, "value"), lookup(e, "valueFrom")
	if v == nil || v.Kind != yaml.ScalarNode || v.Tag == yamlNullTag || (from != nil && from.Tag != yamlNullTag) {
		return nil
	}
	return &v.Value
}

// templateFuncs returns the Template functions RenderedContainers documents,
// bound to rc.
func templateFuncs(rc *RenderedContainers) template.FuncMap {
	return template.FuncMap{
		"env": func(name string) (string, error) {
			return rc.envValue("", name)
		},
		"envOr": func(name, fallback string) (string, error) {
			if name == "" {
				return "", errors.New(errors.ErrCodeInvalidRequest, "envOr needs an env name")
			}
			values, err := rc.envValues("", name)
			if err != nil {
				return "", err
			}
			if len(values) > 0 {
				return single(values, "env "+name)
			}
			for _, c := range rc.containers {
				if c.envFrom {
					return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"container %s takes env vars from envFrom, which the render does not show, so it may set %s",
						c.name, name))
				}
			}
			return fallback, nil
		},
		"containerEnv": func(container, name string) (string, error) {
			if container == "" {
				return "", errors.New(errors.ErrCodeInvalidRequest, "containerEnv needs a container name")
			}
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
	n, err := ParseNormalizedImageRef(ref)
	if err != nil || !n.LatestAdded {
		return ref
	}
	return ref + ":latest"
}

func (rc *RenderedContainers) envValue(container, name string) (string, error) {
	values, err := rc.envValues(container, name)
	if err != nil {
		return "", err
	}
	return single(values, scoped("env "+name, container))
}

// envValues returns the value of env var name on each container, or on each
// container named container when it is non-empty. It returns an
// ErrCodeInvalidRequest error when one sets name by valueFrom or with no
// value.
func (rc *RenderedContainers) envValues(container, name string) ([]string, error) {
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
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"container %s sets env %s by valueFrom or with no value, which the render does not show",
				c.name, name))
		}
		values = append(values, *v)
	}
	return values, nil
}

func (rc *RenderedContainers) argValue(flag string) (string, error) {
	if flag == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest, "arg needs a flag")
	}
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
		n, err := ParseNormalizedImageRef(c.image)
		if err != nil {
			return "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("container %s image %q", container, c.image), stderrors.Unwrap(err))
		}
		if n.Tag == "" || n.LatestAdded {
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("container %s image %q has no tag", container, c.image))
		}
		values = append(values, n.Tag)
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
	values = sets.List(sets.New(values...))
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
