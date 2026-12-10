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
	stderrors "errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
)

// DeclaredImagesFile is the name of the file, beside a component's values in
// recipes/components/<name>/, that declares the images it deploys that no
// default render shows, and the values paths that pin the images its chart
// renders.
const DeclaredImagesFile = "images.yaml"

const declaredRereadHint = "Add an entry for that version. Re-read any images its operator launches, " +
	"and update any rendered list for that version"

// launchingComponents names the components whose operators launch images
// that no render of their chart shows. A component belongs here only if every
// entry of its images.yaml must list launched images. A component whose
// entries hold only rendered images must not be added.
var launchingComponents = []string{"agentgateway", "grove", "runai-cluster"}

// LaunchingComponents returns the components whose operators launch images
// that no render of their chart shows. ParseDeclaredImages rejects an entry of
// one of them that lists no launched images.
func LaunchingComponents() []string {
	return slices.Clone(launchingComponents)
}

// DeclaredImages lists the images a component's operator launches at run
// time, which rendering its chart does not show, and how to pin the images
// its chart renders.
//
// Each entry is recorded against the chart version it was read for, so a pin
// bump has no entry until someone re-reads its images at the new version.
type DeclaredImages struct {
	Component string          `yaml:"component"`
	Charts    []DeclaredChart `yaml:"charts"`
}

// DeclaredChart lists the declared images of one chart version. Launched
// holds the images the chart's operator launches at run time. Rendered holds
// the images the chart renders by tag, each with how to pin it. An empty
// Rendered means they are not recorded.
type DeclaredChart struct {
	Repository    string          `yaml:"repository"`
	Chart         string          `yaml:"chart"`
	SourceVersion string          `yaml:"sourceVersion"`
	Launched      []DeclaredImage `yaml:"launched"`
	Rendered      []RenderedImage `yaml:"rendered"`
}

// DeclaredImage is one declared image reference. Source says where the
// reference comes from, such as the env var the operator reads.
//
// Template, when set, is a text/template that rebuilds the reference from the
// rendered operator containers, with the functions RenderedContainers
// documents. Image is then the reference at the component's default values.
type DeclaredImage struct {
	Image    string `yaml:"image"`
	Template string `yaml:"template,omitempty"`
	Source   string `yaml:"source"`
}

// ParseDeclaredImages decodes and validates the images.yaml document of the
// named component. It returns an ErrCodeInvalidRequest error for an empty
// document, an unknown field, a missing required field, a second YAML
// document, a component other than component, a duplicate entry or image, an
// entry with no launched or rendered image, an entry with no launched image
// when component is in LaunchingComponents, a launched image that is not a
// valid reference with a tag or digest, or a template that does not parse. A
// rendered image is also rejected when it has no tag or has a digest, has both
// or neither of pins and a blockedBy, has an empty pins, has a pin with no form
// or several or that sets clearTag without digest, names an empty, malformed
// or overlapping path, or has a blockedBy that is not an https URL with a
// hostname and no credentials.
func ParseDeclaredImages(component string, data []byte) (*DeclaredImages, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var d DeclaredImages
	if err := dec.Decode(&d); err != nil {
		if stderrors.Is(err, io.EOF) {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("declared images document of component %q is empty", component))
		}
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("parse declared images of component %q", component), err)
	}
	var extra any
	if err := dec.Decode(&extra); !stderrors.Is(err, io.EOF) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("declared images of component %q hold more than one YAML document", component))
	}
	if d.Component != component {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"declared images of component %q name component %q", component, d.Component))
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

func (d *DeclaredImages) validate() error {
	if len(d.Charts) == 0 {
		return d.invalid("declares no charts")
	}
	seen := map[string]struct{}{}
	for _, c := range d.Charts {
		repository, version := repositoryKey(c.Repository), chartVersionKey(c.Repository, c.SourceVersion)
		if repository == "" || c.Chart == "" || version == "" {
			return d.invalid("chart entry needs repository, chart and sourceVersion")
		}
		key := fmt.Sprintf("chart %s %s@%s", repository, path.Base(c.Chart), version)
		if err := d.checkEntry(seen, key, c.Launched); err != nil {
			return err
		}
		if len(c.Launched) == 0 && slices.Contains(launchingComponents, d.Component) {
			return d.invalid(fmt.Sprintf("%s lists no launched images, which every entry of a component in "+
				"LaunchingComponents needs. Restore them, or, if its operator no longer launches images its chart "+
				"does not render, remove %q from launchingComponents in pkg/bom/declared.go", key, d.Component))
		}
		if len(c.Launched) == 0 && len(c.Rendered) == 0 {
			return d.invalid(key + " lists no launched or rendered images")
		}
		if err := d.checkRendered(key, c.Rendered); err != nil {
			return err
		}
	}
	return nil
}

func (d *DeclaredImages) checkEntry(seen map[string]struct{}, key string, images []DeclaredImage) error {
	if _, dup := seen[key]; dup {
		return d.invalid("duplicate entry for " + key)
	}
	seen[key] = struct{}{}
	refs := map[string]struct{}{}
	for _, i := range images {
		if err := validImageRef(i.Image); err != nil {
			return d.invalid(fmt.Sprintf("%s: image %q: %v", key, i.Image, err))
		}
		if i.Source == "" {
			return d.invalid(fmt.Sprintf("%s: image %q has no source", key, i.Image))
		}
		if i.Template != "" {
			if _, err := parseTemplate(i.Template, nil); err != nil {
				return d.invalid(fmt.Sprintf("%s: image %q template: %v", key, i.Image, err))
			}
		}
		if _, dup := refs[i.Image]; dup {
			return d.invalid(fmt.Sprintf("%s lists image %q twice", key, i.Image))
		}
		refs[i.Image] = struct{}{}
	}
	return nil
}

func (d *DeclaredImages) invalid(msg string) error {
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("declared images of component %q: %s", d.Component, msg))
}

// repositoryKey returns repository with every trailing slash removed, the
// form pkg/helm renders an OCI chart from, so spellings that render the same
// chart compare equal.
func repositoryKey(repository string) string {
	return strings.TrimRight(repository, "/")
}

// chartVersionKey returns version in the form a deployer installs it from
// repository, so spellings that name the same chart compare equal. An OCI tag
// keeps its leading "v" and decodes "_" to "+" as helm.ChartVersion does. Any
// other repository drops a leading "v", as deployer.NormalizeVersion does and
// as Helm resolves a version from a repository index.
func chartVersionKey(repository, version string) string {
	if isOCI(repository) {
		return helm.ChartVersion(repository, version)
	}
	return strings.TrimPrefix(version, "v")
}

// sameChartVersion reports whether entryVersion, read from entryRepository,
// and version, read from repository, name the same chart. Each is first read
// by its own repository's rules. A leading "v" does not count when either
// repository is not OCI, since a chart that index resolution names with or
// without it carries the same tag when mirrored to or from OCI.
func sameChartVersion(entryRepository, entryVersion, repository, version string) bool {
	e, q := chartVersionKey(entryRepository, entryVersion), chartVersionKey(repository, version)
	if isOCI(entryRepository) != isOCI(repository) {
		e, q = strings.TrimPrefix(e, "v"), strings.TrimPrefix(q, "v")
	}
	return e == q
}

func isOCI(repository string) bool {
	return strings.HasPrefix(repository, "oci://")
}

// validImageRef rejects a reference that does not parse or that names neither
// a tag nor a digest, which a runtime would resolve to a moving latest tag.
func validImageRef(ref string) error {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return err
	}
	if reference.IsNameOnly(named) {
		return stderrors.New("needs a tag or digest")
	}
	return nil
}

// ChartFor returns the entry for a deployed chart. Charts match by the last
// path segment of chart and by version, and the entry from repository wins.
// Versions compare in the form a deployer installs them, each read by its own
// repository's rules, so over HTTP or HTTPS a leading "v" does not count, and
// for an OCI repository "_" and "+" are the same. A leading "v" also does not
// count between an OCI and a non-OCI repository. When repository has no entry
// for the chart at any version, as for a chart mirrored to an internal
// repository, the only entry from another repository with that chart and
// version applies. It returns an ErrCodeInvalidRequest error when no entry
// applies, or when several do.
func (d *DeclaredImages) ChartFor(repository, chart, version string) (*DeclaredChart, error) {
	var matches []*DeclaredChart
	repositoryKnown := false
	for i := range d.Charts {
		c := &d.Charts[i]
		if path.Base(c.Chart) != path.Base(chart) {
			continue
		}
		sameVersion := sameChartVersion(c.Repository, c.SourceVersion, repository, version)
		if repositoryKey(c.Repository) == repositoryKey(repository) {
			if sameVersion {
				return c, nil
			}
			repositoryKnown = true
		} else if sameVersion {
			matches = append(matches, c)
		}
	}
	deployed := fmt.Sprintf("chart %s %s@%s", repository, path.Base(chart), version)
	if repositoryKnown {
		matches = nil
	}
	switch len(matches) {
	case 0:
		return nil, d.invalid("no entry for " + deployed + ". " + declaredRereadHint)
	case 1:
		return matches[0], nil
	}
	return nil, d.invalid(fmt.Sprintf("%s matches %d entries from other repositories. Add an entry for %s",
		deployed, len(matches), repository))
}
