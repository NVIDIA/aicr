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
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/valuepath"
)

// DeclaredImagesFile is the name of the file, beside a component's values in
// recipes/components/<name>/, that declares the images it deploys that no
// default render shows, and how to pin them and the images its chart renders
// by digest.
const DeclaredImagesFile = "images.yaml"

const declaredRereadHint = "Add an entry for that version. Re-read any images its operator launches and " +
	"the values paths their pins name, and update any rendered list for that version"

const declaredManifestRereadHint = "Add a manifests entry whose operatorImage is the operator image its " +
	"manifests deploy, and re-read the images that operator launches"

const declaredValueRereadHint = "Add a values entry for that value and operator version, and re-read the images " +
	"the operator launches for them"

const operatorsNotRead = "the entry that applies lists its launched images under operators, which this lookup does not read"

// launchingComponents names the components whose operators launch images
// that no render of their chart or manifests shows. A component belongs here
// only if every entry of its images.yaml must list launched images. A
// component whose entries hold only rendered images must not be added.
var launchingComponents = []string{"agentgateway", "grove", "kubeflow-training-operator", "runai-cluster"}

// LaunchingComponents returns the components whose operators launch images
// that no render of their chart or manifests shows. ParseDeclaredImages
// rejects an entry of one of them that lists neither a launched image nor an
// operator.
func LaunchingComponents() []string {
	return slices.Clone(launchingComponents)
}

// DeclaredImages lists the images a component's operator launches at run
// time, which rendering its chart or manifests does not show, and how to pin
// them and the images its chart renders.
//
// Each entry is recorded against what it was read for, so a pin bump, a new
// operator image or a new value has no entry until someone adds one for it.
// Charts applies to a component that deploys a Helm chart. Manifests and
// Values apply to one that deploys neither a Helm chart nor a Kustomize
// source, Manifests when its manifests run the operator, and Values when they
// hold a resource that another component's operator reads.
type DeclaredImages struct {
	Component string             `yaml:"component"`
	Charts    []DeclaredChart    `yaml:"charts"`
	Manifests []DeclaredManifest `yaml:"manifests"`
	Values    []DeclaredValue    `yaml:"values"`
}

// DeclaredChart lists the declared images of one chart version. Launched
// holds the images the chart's operators launch at run time, each with how
// to pin it when that is recorded, and Operators the same images listed under
// the operator that launches them. The charts entries of a file use at most
// one of the two. Rendered holds the images the chart renders by tag, each
// with how to pin it. An empty Rendered means they are not recorded.
type DeclaredChart struct {
	Repository    string             `yaml:"repository"`
	Chart         string             `yaml:"chart"`
	SourceVersion string             `yaml:"sourceVersion"`
	Launched      []DeclaredImage    `yaml:"launched"`
	Operators     []DeclaredOperator `yaml:"operators"`
	Rendered      []RenderedImage    `yaml:"rendered"`
}

// DeclaredOperator lists the images one operator launches at run time.
// Container names the operator's container, and Image is the reference that
// container runs in the build the list was read for. An empty Launched means
// the operator launches nothing.
type DeclaredOperator struct {
	Container string          `yaml:"container"`
	Image     string          `yaml:"image"`
	Launched  []DeclaredImage `yaml:"launched"`
}

// DeclaredManifest lists the images an operator launches at run time, keyed on
// OperatorImage, the operator's image reference as the component's vendored
// manifests name it.
type DeclaredManifest struct {
	OperatorImage string          `yaml:"operatorImage"`
	Launched      []DeclaredImage `yaml:"launched"`
}

// DeclaredValue lists the images an operator that another component deploys
// launches at run time for this one, keyed on a value of this component and
// the operator's version. Path is the dot-separated path of the value, and
// Value the text it prints as. OperatorComponent names the component whose
// chart deploys the operator, and SourceVersion that chart's version.
// Operators holds the images under the operator of that chart that launches
// them.
type DeclaredValue struct {
	Path              string             `yaml:"path"`
	Value             string             `yaml:"value"`
	OperatorComponent string             `yaml:"operatorComponent"`
	SourceVersion     string             `yaml:"sourceVersion"`
	Operators         []DeclaredOperator `yaml:"operators"`
}

// DeclaredImage is one declared image reference. Source says where the
// reference comes from, such as the env var the operator reads.
//
// Template, when set, is a text/template that rebuilds the reference from the
// rendered operator containers, with the functions RenderedContainers
// documents. Image is then the reference at the component's default values. An
// item of a values entry takes no template.
//
// EnabledBy, when non-nil, is the dot-separated path of the chart value that
// turns on what deploys the image, such as a subchart's enabled flag. Image
// is then the reference at the component's default values with that value
// on, and Template resolves against the chart rendered with them. Only an
// item of a charts entry takes it.
//
// Pins and BlockedBy say how to pin Image by digest, as on a RenderedImage.
// An item takes at most one, neither when Image has a digest, and Pins only
// on a charts entry. Both are optional, so an item with neither has not
// recorded its pin.
type DeclaredImage struct {
	Image     string      `yaml:"image"`
	Template  string      `yaml:"template,omitempty"`
	Source    string      `yaml:"source"`
	EnabledBy *string     `yaml:"enabledBy,omitempty"`
	Pins      []*ImagePin `yaml:"pins,omitempty"`
	BlockedBy *string     `yaml:"blockedBy,omitempty"`
}

// PinnableImage returns i's image with what it records about pinning it.
func (i DeclaredImage) PinnableImage() PinnableImage {
	return PinnableImage{Image: i.Image, Pins: i.Pins, BlockedBy: i.BlockedBy, EnabledBy: i.EnabledBy}
}

// checkPinsOrBlocker returns the paths i's pins write, each with its pin. It
// fails when i has pins or a blocker and its image is already pinned by
// digest, has both, has an empty pins, has a pin with no form or several or
// that uses clearTag without digest, or has a blocker that is not an https
// URL with a hostname and no credentials. i.Image must already have passed
// validImageRef.
func (i DeclaredImage) checkPinsOrBlocker() ([]writtenPath, error) {
	if i.Pins == nil && i.BlockedBy == nil {
		return nil, nil
	}
	// A valid reference has no other @, so a digest is the only part of it
	// ParseImageRef splits there.
	if ParseImageRef(i.Image).Digest != "" {
		return nil, stderrors.New("is already pinned by digest, so it takes neither pins nor blockedBy")
	}
	return pinPaths(i.Pins, i.BlockedBy,
		"Give a pin for every chart value that sets the image, or a blockedBy URL when no chart value can pin it")
}

// ParseDeclaredImages decodes and validates the images.yaml document of the
// named component. An enabledBy, operators, pins or blockedBy with no value
// decodes as absent. It returns an ErrCodeInvalidRequest error for:
//
//   - an empty document, an unknown field, a missing required field, or a
//     second YAML document
//   - a component other than component, more than one of charts, manifests and
//     values entries, a duplicate entry, or two items of one list with the
//     same image and enabledBy
//   - a charts entry with no launched or rendered image and no operator, a
//     manifests entry with no launched image, a values entry with no operator,
//     or a charts entry with neither a launched image nor an operator when
//     component is in LaunchingComponents
//   - a file whose charts entries hold both a launched list and operators
//   - an empty operators, or an operator with no launched list, with a
//     container that is not a valid container name, or with an image that is
//     not a valid reference with a tag or digest
//   - two operators of one entry with the same container and with images that
//     NormalizedImageRef.SameBuild matches, which includes the same name and
//     tag at another registry
//   - a manifests entry with no operatorImage or one that is not a valid
//     reference with a tag or digest
//   - a values entry with no path, value, operatorComponent or sourceVersion,
//     with a path that is malformed, with component as its operatorComponent,
//     or with a path or operatorComponent other than the first entry's
//   - a launched image that is not a valid reference with a tag or digest, or
//     a template that does not parse
//   - a rendered image with no tag or with a digest, with both or neither of
//     pins and a blockedBy, with an empty pins, with a pin that has no form or
//     several or sets clearTag without digest, that names an empty or
//     malformed path, or with a blockedBy that is not an https URL with a
//     hostname and no credentials
//   - a launched image with both pins and a blockedBy, with either one and a
//     digest, with pins on a manifests or values entry, or whose pins or
//     blockedBy break a rule for a rendered image other than needing one of
//     them
//   - a launched or rendered pin path that overlaps any other pin path of its
//     entry, except a pin identical to one of another item of the same image,
//     written the same way
//   - an enabledBy of a launched or rendered image that is an empty string,
//     is not a well-formed dotted path, equals, contains or lies under a path
//     a launched or rendered image of its entry pins, or contains or lies
//     under another enabledBy of its entry
//   - an enabledBy with a value on a launched image of a manifests or values
//     entry, or a template on one of a values entry
func ParseDeclaredImages(component string, data []byte) (*DeclaredImages, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var d DeclaredImages
	switch found, err := fileformat.DecodeOne(dec, &d, new(any)); found {
	case fileformat.NoDocument:
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("declared images document of component %q is empty", component))
	case fileformat.BadDocument:
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("parse declared images of component %q", component), err)
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("declared images of component %q hold more than one YAML document", component))
	case fileformat.OneDocument:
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
	if len(d.Charts) == 0 && len(d.Manifests) == 0 && len(d.Values) == 0 {
		return d.invalid("declares no charts, manifests or values")
	}
	if len(d.Values) > 0 && (len(d.Charts) > 0 || len(d.Manifests) > 0) {
		return d.invalid("declares values entries beside charts or manifests entries. Keep one kind")
	}
	if len(d.Charts) > 0 && len(d.Manifests) > 0 {
		return d.invalid("declares both charts and manifests entries. A component that deploys an external Helm " +
			"chart takes charts entries only, and one with neither a chart nor a Kustomize source takes manifests or values entries")
	}
	seen := map[string]struct{}{}
	for _, c := range d.Charts {
		repository, version := repositoryKey(c.Repository), chartVersionKey(c.Repository, c.SourceVersion)
		if repository == "" || c.Chart == "" || version == "" {
			return d.invalid("chart entry needs repository, chart and sourceVersion")
		}
		key := fmt.Sprintf("chart %s %s@%s", repository, path.Base(c.Chart), version)
		if c.Launched != nil && d.HasChartOperators() {
			return d.invalid(key + " has a launched list in a file that uses operators. Keep one form in the file")
		}
		if err := d.checkEntry(seen, key, c.Launched); err != nil {
			return err
		}
		operators, err := d.checkOperators(key, c.Operators)
		if err != nil {
			return err
		}
		if len(c.Launched) == 0 && len(operators) == 0 && slices.Contains(launchingComponents, d.Component) {
			return d.invalid(fmt.Sprintf("%s lists no launched images, which every entry of a component in "+
				"LaunchingComponents needs. Restore them, or, if its operator no longer launches images its chart "+
				"does not render, remove %q from launchingComponents in pkg/bom/declared.go", key, d.Component))
		}
		if len(c.Launched) == 0 && len(operators) == 0 && len(c.Rendered) == 0 {
			return d.invalid(key + " lists no launched or rendered images")
		}
		written, err := d.checkRendered(key, c.Rendered)
		if err != nil {
			return err
		}
		lists := append([]launchedList{{label: launchedLabel, items: c.Launched}}, operators...)
		for _, l := range lists {
			if written, err = d.checkLaunchedPins(key, l, written); err != nil {
				return err
			}
		}
		var gates []gatePath
		for _, l := range lists {
			for _, i := range l.items {
				if gates, err = d.checkEnabledBy(key, l.label, i.Image, i.EnabledBy, written, gates); err != nil {
					return err
				}
			}
		}
		for _, i := range c.Rendered {
			if gates, err = d.checkEnabledBy(key, renderedLabel, i.Image, i.EnabledBy, written, gates); err != nil {
				return err
			}
		}
	}
	for _, m := range d.Manifests {
		if m.OperatorImage == "" {
			return d.invalid("manifest entry needs operatorImage")
		}
		if _, err := validImageRef(m.OperatorImage); err != nil {
			return d.invalid(fmt.Sprintf("manifest entry operatorImage %q: %v", m.OperatorImage, err))
		}
		key := "operator image " + m.OperatorImage
		if err := d.checkEntry(seen, key, m.Launched); err != nil {
			return err
		}
		for _, i := range m.Launched {
			if i.EnabledBy != nil {
				return d.invalid(fmt.Sprintf("%s: launched image %q has enabledBy, which a manifests entry does not take. "+
					"No chart value turns on an image the operator of vendored manifests launches", key, i.Image))
			}
			if i.Pins != nil && ParseImageRef(i.Image).Digest == "" {
				return d.invalid(fmt.Sprintf("%s: launched image %q has pins, which a manifests entry does not take. "+
					"Set the reference by digest in the vendored manifest, after which the item is declared by digest "+
					"and takes neither pins nor blockedBy, or give a blockedBy URL when the manifest cannot set the "+
					"reference", key, i.Image))
			}
			if _, err := i.checkPinsOrBlocker(); err != nil {
				return d.invalid(fmt.Sprintf("%s: launched image %q %v", key, i.Image, err))
			}
		}
		if len(m.Launched) == 0 {
			return d.invalid(key + " lists no launched images, which every manifests entry needs. Restore them, " +
				"or, if its operator no longer launches images its manifests do not render, remove the entry")
		}
	}
	for _, v := range d.Values {
		if err := d.checkValue(seen, v); err != nil {
			return err
		}
	}
	return nil
}

func (d *DeclaredImages) checkValue(seen map[string]struct{}, v DeclaredValue) error {
	// The entry names no repository, and one that is not OCI ignores a leading "v".
	version := chartVersionKey("", v.SourceVersion)
	if v.Path == "" || v.Value == "" || v.OperatorComponent == "" || version == "" {
		return d.invalid("values entry needs path, value, operatorComponent and sourceVersion")
	}
	if !wellFormedValuePath(v.Path) {
		return d.invalid(fmt.Sprintf("values entry path %q is not a well-formed dotted path. %s", v.Path, valuePathRule))
	}
	if v.OperatorComponent == d.Component {
		return d.invalid("values entry names the component itself as operatorComponent. Name the component whose chart " +
			"deploys the operator")
	}
	if first := d.Values[0]; v.Path != first.Path || v.OperatorComponent != first.OperatorComponent {
		return d.invalid(fmt.Sprintf("values entries name both %q with %s and %q with %s. Every values entry of a file "+
			"names the same path and operatorComponent", first.Path, first.OperatorComponent, v.Path, v.OperatorComponent))
	}
	key := fmt.Sprintf("%s %q with %s@%s", v.Path, v.Value, v.OperatorComponent, version)
	if err := d.checkEntry(seen, key, nil); err != nil {
		return err
	}
	operators, err := d.checkOperators(key, v.Operators)
	if err != nil {
		return err
	}
	if len(operators) == 0 {
		return d.invalid(key + " lists no operators, which every values entry needs. Restore them, or remove the entry")
	}
	for _, l := range operators {
		for _, i := range l.items {
			if i.EnabledBy != nil || i.Template != "" {
				return d.invalid(fmt.Sprintf("%s: %s %q has enabledBy or template, which a values entry does not "+
					"take. Both read a chart, and the component deploys none", key, l.label, i.Image))
			}
			if i.Pins != nil && ParseImageRef(i.Image).Digest == "" {
				return d.invalid(fmt.Sprintf("%s: %s %q has pins, which a values entry does not take. Set the "+
					"reference by digest in the resource the operator reads and declare it by digest, or give a blockedBy "+
					"URL when the resource cannot set it", key, l.label, i.Image))
			}
			if _, err := i.checkPinsOrBlocker(); err != nil {
				return d.invalid(fmt.Sprintf("%s: %s %q %v", key, l.label, i.Image, err))
			}
		}
	}
	return nil
}

// launchedList is the launched list of a charts entry or of one of an entry's
// operators. label names its items in errors and differs between the lists of
// one entry.
type launchedList struct {
	label string
	items []DeclaredImage
}

// checkOperators validates the operators of the entry named key and returns
// the launched list of each.
func (d *DeclaredImages) checkOperators(key string, operators []DeclaredOperator) ([]launchedList, error) {
	if operators != nil && len(operators) == 0 {
		return nil, d.invalid(key + ": operators is empty. List at least one operator")
	}
	lists := make([]launchedList, 0, len(operators))
	builds := make([]NormalizedImageRef, 0, len(operators))
	for n, op := range operators {
		if op.Container == "" || op.Image == "" {
			return nil, d.invalid(fmt.Sprintf("%s: operator %d needs container and image", key, n+1))
		}
		if problems := validation.IsDNS1123Label(op.Container); len(problems) > 0 {
			return nil, d.invalid(fmt.Sprintf("%s: operator %d container is not a valid container name: %s",
				key, n+1, strings.Join(problems, "; ")))
		}
		build, err := validImageRef(op.Image)
		if err != nil {
			return nil, d.invalid(fmt.Sprintf("%s: operator %d image is not a valid reference with a tag or digest", key, n+1))
		}
		name := op.describe()
		for m, other := range operators[:n] {
			if other.Container == op.Container && builds[m].SameBuild(build) {
				return nil, d.invalid(fmt.Sprintf("%s: %s and %s count as the same build. Keep one, or name "+
					"each by digest when they are two builds", key, other.describe(), name))
			}
		}
		if op.Launched == nil {
			return nil, d.invalid(fmt.Sprintf("%s: %s has no launched list. List the images it launches, or write "+
				"launched: [] when it launches none", key, name))
		}
		if err := d.checkItems(key+": "+name, op.Launched); err != nil {
			return nil, err
		}
		builds = append(builds, build)
		lists = append(lists, launchedList{label: name + " " + launchedLabel, items: op.Launched})
	}
	return lists, nil
}

// describe returns o's container, quoted, and its image, for an error.
func (o DeclaredOperator) describe() string {
	return fmt.Sprintf("operator %q (%s)", o.Container, o.Image)
}

func (d *DeclaredImages) checkEntry(seen map[string]struct{}, key string, images []DeclaredImage) error {
	if _, dup := seen[key]; dup {
		return d.invalid("duplicate entry for " + key)
	}
	seen[key] = struct{}{}
	return d.checkItems(key, images)
}

// checkItems validates the launched list of the entry or operator named key,
// apart from the pins and enabledBy of its items.
func (d *DeclaredImages) checkItems(key string, images []DeclaredImage) error {
	items := map[itemKey]struct{}{}
	for _, i := range images {
		if _, err := validImageRef(i.Image); err != nil {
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
		item := newItemKey(i.Image, i.EnabledBy)
		if _, dup := items[item]; dup {
			return d.invalid(fmt.Sprintf("%s lists image %s twice", key, item.describe()))
		}
		items[item] = struct{}{}
	}
	return nil
}

// checkLaunchedPins validates the pins and blockedBy of list, a launched list
// of the charts entry named key. written holds the paths that the pins of the
// entry's rendered images write, and those of the launched lists already
// checked. No two of them overlap. It returns written with the paths list's
// pins write appended, and fails when any two of those paths overlap as
// overlappingPaths reports.
func (d *DeclaredImages) checkLaunchedPins(key string, list launchedList, written []writtenPath) ([]writtenPath, error) {
	for _, i := range list.items {
		paths, err := i.checkPinsOrBlocker()
		if err != nil {
			return nil, d.invalid(fmt.Sprintf("%s: %s %q %v", key, list.label, i.Image, err))
		}
		for _, w := range paths {
			if !wellFormedValuePath(w.path) {
				return nil, d.invalid(fmt.Sprintf("%s: %s %q: path %q is not a well-formed dotted path. %s",
					key, list.label, i.Image, w.path, valuePathRule))
			}
			w.label, w.itemKey, w.order = list.label, newItemKey(i.Image, i.EnabledBy), len(written)
			written = append(written, w)
		}
	}
	// The paths checked before do not overlap one another, so the later path
	// of an overlap is one of list's.
	if later, earlier, found := overlappingPaths(written); found {
		return nil, d.invalid(fmt.Sprintf("%s: %s %s: path %q overlaps path %q, which %s %s already writes",
			key, later.label, later.describe(), later.path, earlier.path, earlier.label, earlier.describe()))
	}
	return written, nil
}

// checkEnabledBy validates the enabledBy of one item of the entry named key.
// Its errors call the item label, such as "launched image" or "rendered image",
// followed by image. written holds the paths the pins of the entry's launched
// and rendered images write, and gates the enabledBy of the entry's items
// checked before this one. It returns gates with this item's enabledBy added.
func (d *DeclaredImages) checkEnabledBy(key, label, image string, enabledBy *string,
	written []writtenPath, gates []gatePath) ([]gatePath, error) {

	if enabledBy == nil {
		return gates, nil
	}
	p := *enabledBy
	if p == "" {
		return nil, d.invalid(fmt.Sprintf("%s: %s %q has an empty enabledBy. Name the chart value that turns it on, "+
			"or remove the key", key, label, image))
	}
	if !wellFormedValuePath(p) {
		return nil, d.invalid(fmt.Sprintf("%s: %s %q: enabledBy %q is not a well-formed dotted path. %s",
			key, label, image, p, valuePathRule))
	}
	for _, w := range written {
		if atOrBelow(p, w.path) || atOrBelow(w.path, p) {
			return nil, d.invalid(fmt.Sprintf("%s: %s %q: enabledBy %q overlaps path %q, which %s %q pins, "+
				"so the pin would overwrite the value that turns the image on", key, label, image, p, w.path, w.label,
				w.image))
		}
	}
	for _, g := range gates {
		if p != g.path && (atOrBelow(p, g.path) || atOrBelow(g.path, p)) {
			return nil, d.invalid(fmt.Sprintf("%s: %s %q: enabledBy %q overlaps enabledBy %q, which %s %q has. "+
				"The values that turn an entry's items on set each enabledBy to true, and a value set to true cannot "+
				"hold another", key, label, image, p, g.path, g.label, g.image))
		}
	}
	return append(gates, gatePath{path: p, label: label, image: image}), nil
}

// gatePath is an enabledBy of an item of a charts entry, with the item's
// label and image.
type gatePath struct {
	path  string
	label string
	image string
}

func (d *DeclaredImages) invalid(msg string) error {
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("declared images of component %q: %s", d.Component, msg))
}

// undeclaredOperatorError reports an operator image no manifests entry names,
// or a value and operator version no values entry names.
type undeclaredOperatorError string

func (e undeclaredOperatorError) Error() string { return string(e) }

// IsUndeclaredOperator reports whether err was caused by manifests that run an
// operator image no manifests entry names, or by a value and operator version
// no values entry names.
func IsUndeclaredOperator(err error) bool {
	_, ok := stderrors.AsType[undeclaredOperatorError](err)
	return ok
}

func (d *DeclaredImages) undeclaredOperator(msg string) error {
	return errors.Wrap(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("declared images of component %q", d.Component), undeclaredOperatorError(msg))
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

// validImageRef returns ref parsed. It rejects a reference that does not parse
// or that names neither a tag nor a digest, which a runtime would resolve to a
// moving latest tag.
func validImageRef(ref string) (NormalizedImageRef, error) {
	n, err := ParseNormalizedImageRef(ref)
	if err != nil {
		return NormalizedImageRef{}, stderrors.Unwrap(err)
	}
	if n.LatestAdded {
		return NormalizedImageRef{}, stderrors.New("needs a tag or digest")
	}
	return n, nil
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
	if len(d.Charts) == 0 && len(d.Manifests)+len(d.Values) > 0 {
		kind := "manifests"
		if len(d.Values) > 0 {
			kind = "values"
		}
		return nil, d.invalid(fmt.Sprintf("%s entries do not apply to a component that deploys %s. "+
			"Replace them with charts entries for that chart", kind, deployed))
	}
	if repositoryKnown {
		matches = nil
	}
	switch len(matches) {
	case 0:
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("declared images of component %q", d.Component),
			noChartEntryError("no entry for "+deployed+". "+declaredRereadHint))
	case 1:
		return matches[0], nil
	}
	return nil, d.invalid(fmt.Sprintf("%s matches %d entries from other repositories. Add an entry for %s",
		deployed, len(matches), repository))
}

// ManifestsFor returns, in file order, the manifest entries whose OperatorImage
// is in images, the container images a component's manifests run as
// ExtractContainerImagesFromYAML returns them. References compare literally. It
// returns an ErrCodeInvalidRequest error when d has only charts entries or only
// values entries, when images is empty, when no entry matches, or when images
// holds a reference no entry names to the repository an entry's OperatorImage
// names, such as another tag, digest, letter case or Docker Hub spelling, or to
// that repository's path at another registry, unless that operator still runs
// or, for another tag or digest, its repository does. For no matching entry and
// for such a reference, IsUndeclaredOperator reports true and the error comes
// with the entries whose OperatorImage is in images.
func (d *DeclaredImages) ManifestsFor(images []string) ([]*DeclaredManifest, error) {
	if len(d.Manifests) == 0 && len(d.Charts) > 0 {
		return nil, d.invalid("charts entries do not apply to a component that deploys manifests and no chart. " +
			"Replace them with manifests entries for its operator image, or with values entries when another component " +
			"deploys the operator")
	}
	if len(d.Values) > 0 {
		return nil, d.invalid("declares values entries, which the component's values select and not the images its manifests run")
	}
	if len(images) == 0 {
		return nil, d.invalid("its manifests run no container, so no manifests entry can match them")
	}
	var out []*DeclaredManifest
	declared := map[string]bool{}
	repositories := map[string]bool{}
	paths := map[string][]string{}
	for i, m := range d.Manifests {
		if slices.Contains(images, m.OperatorImage) {
			out = append(out, &d.Manifests[i])
		}
		declared[m.OperatorImage] = true
		repositories[imageRepository(m.OperatorImage)] = true
		p := repositoryPath(m.OperatorImage)
		paths[p] = append(paths[p], m.OperatorImage)
	}
	for _, image := range images {
		if !declared[image] && repositories[imageRepository(image)] {
			return out, d.undeclaredOperator(fmt.Sprintf("no entry for operator image %s, which its manifests deploy. %s",
				image, declaredManifestRereadHint))
		}
		if repositories[imageRepository(image)] {
			continue
		}
		if op, moved := movedOperator(image, paths[repositoryPath(image)], images); moved {
			return out, d.undeclaredOperator(fmt.Sprintf("its manifests deploy %s, the repository of operator image %s at "+
				"another registry, so no manifests entry names the images it launches", image, op))
		}
	}
	if len(out) == 0 {
		return nil, d.undeclaredOperator(fmt.Sprintf("no entry for an operator image among the images its manifests deploy, %q. %s",
			slices.Compact(slices.Sorted(slices.Values(images))), declaredManifestRereadHint))
	}
	return out, nil
}

// ValueFor returns the values entry for a component deployed with values, its
// resolved values, beside components whose chart versions chartVersions holds
// by component name. An entry applies when the value at its Path prints as its
// Value, and its OperatorComponent is deployed at its SourceVersion, where a
// leading "v" does not count. It returns an ErrCodeInvalidRequest error when:
//   - d has no values entries
//   - no entry applies, which includes a value that is absent, null, a map or
//     a list, and an operator component that chartVersions does not hold.
//     IsUndeclaredOperator reports true for this error only.
func (d *DeclaredImages) ValueFor(values map[string]any, chartVersions map[string]string) (*DeclaredValue, error) {
	if len(d.Values) == 0 {
		return nil, d.invalid("has no values entries")
	}
	key := d.Values[0]
	deployed := "a missing or non-scalar value"
	value, _ := valuepath.Get(values, key.Path)
	text := ""
	kind := reflect.ValueOf(value).Kind()
	if value != nil && kind != reflect.Map && kind != reflect.Slice && kind != reflect.Array {
		text = fmt.Sprint(value)
		deployed = strconv.Quote(text)
	}
	version, found := chartVersions[key.OperatorComponent]
	for i, v := range d.Values {
		if v.Value == text && sameChartVersion("", v.SourceVersion, "", version) {
			return &d.Values[i], nil
		}
	}
	operator := key.OperatorComponent + "@" + version
	if !found {
		operator = "no " + key.OperatorComponent + " chart"
	}
	return nil, d.undeclaredOperator(fmt.Sprintf("no entry for %s at %s, deployed with %s. %s",
		deployed, key.Path, operator, declaredValueRereadHint))
}

// DeployedComponent describes how a component deploys, for
// DeclaredImages.LaunchedFor and CombineDeclaredImages. Type is TypeHelm,
// TypeKustomize or TypeManifest. Repository, Chart and Version name the chart
// of a TypeHelm component. The rest apply to a TypeManifest component.
// ManifestImages holds the container images its manifests run, Values its
// resolved values, and ChartVersions the chart version of each Helm component
// deployed with it, by component name.
type DeployedComponent struct {
	Type           string
	Repository     string
	Chart          string
	Version        string
	ManifestImages []string
	Values         map[string]any
	ChartVersions  map[string]string
}

// LaunchedFor returns the launched images d declares for c. For a TypeHelm
// component they are those of the charts entry ChartFor selects, and for a
// TypeManifest component those of every manifests entry ManifestsFor selects,
// in file order. It does not read operators, so it returns an
// ErrCodeInvalidRequest error when the charts entry it selects has any, or when
// d has values entries and ValueFor selects one. It also returns the
// ErrCodeInvalidRequest error ChartFor, ValueFor or ManifestsFor returns, the
// last with the images of the entries that come with it, and an
// ErrCodeInvalidRequest error for a TypeKustomize component or any other Type.
func (d *DeclaredImages) LaunchedFor(c DeployedComponent) ([]DeclaredImage, error) {
	switch c.Type {
	case TypeHelm:
		entry, err := d.ChartFor(c.Repository, c.Chart, c.Version)
		if err != nil {
			return nil, err
		}
		if len(entry.Operators) > 0 {
			return nil, d.invalid(operatorsNotRead)
		}
		return entry.Launched, nil
	case TypeManifest:
		if len(d.Values) > 0 {
			if _, err := d.ValueFor(c.Values, c.ChartVersions); err != nil {
				return nil, err
			}
			return nil, d.invalid(operatorsNotRead)
		}
		entries, err := d.ManifestsFor(c.ManifestImages)
		var launched []DeclaredImage
		for _, e := range entries {
			launched = append(launched, e.Launched...)
		}
		return launched, err
	case TypeKustomize:
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q declares images in %s, which does not support a Kustomize source", d.Component,
			DeclaredImagesFile))
	}
	return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q has unknown deployment type %q, want %q, %q or %q",
		d.Component, c.Type, TypeHelm, TypeKustomize, TypeManifest))
}

// TemplatedManifestImage returns the first launched image of a manifests
// entry that has a template, taking entries in file order, and the operator
// image of its entry. ok is false when none has one. A template resolves only
// against a chart render, so nothing resolves one on a manifests entry.
func (d *DeclaredImages) TemplatedManifestImage() (image, operatorImage string, ok bool) {
	for _, m := range d.Manifests {
		for _, i := range m.Launched {
			if i.Template != "" {
				return i.Image, m.OperatorImage, true
			}
		}
	}
	return "", "", false
}

// HasChartOperators reports whether a charts entry of d lists its launched
// images under the operator that launches them.
func (d *DeclaredImages) HasChartOperators() bool {
	return slices.ContainsFunc(d.Charts, func(c DeclaredChart) bool { return len(c.Operators) > 0 })
}

// imageRepository returns the normalized repository of ref, so references that
// differ only in tag, digest, letter case or Docker Hub spelling compare equal.
// A reference that does not parse, such as one with a malformed digest or an
// extra colon, is split by ParseImageRef and its repository cut at the first
// colon, since a repository path holds none, before it is normalized.
func imageRepository(ref string) string {
	ref = strings.ToLower(ref)
	if n, err := ParseNormalizedImageRef(ref); err == nil {
		return n.Name
	}
	r := ParseImageRef(ref)
	repository, _, _ := strings.Cut(r.Repository, ":")
	name := r.Registry + "/" + repository
	if n, err := ParseNormalizedImageRef(name); err == nil {
		return n.Name
	}
	return name
}

// repositoryPath returns the repository of ref without its registry host.
func repositoryPath(ref string) string {
	_, p, _ := strings.Cut(imageRepository(ref), "/")
	return p
}

// pathReference returns ref without its registry host, as its repository path
// with the tag and digest ref names.
func pathReference(ref string) string {
	r := ParseImageRef(ref)
	return repositoryPath(ref) + ":" + r.Tag + "@" + r.Digest
}

// movedOperator returns the operator image in ops, the declared operators with
// the repository path of image at another registry, that image replaces. That
// is one with the tag and digest of image that images does not hold, or, when
// no container runs from the repository of any of ops, the first of them.
func movedOperator(image string, ops, images []string) (string, bool) {
	for _, op := range ops {
		if pathReference(op) == pathReference(image) && !slices.Contains(images, op) {
			return op, true
		}
	}
	runs := func(op string) bool {
		return slices.ContainsFunc(images, func(i string) bool { return imageRepository(i) == imageRepository(op) })
	}
	if len(ops) > 0 && !slices.ContainsFunc(ops, runs) {
		return ops[0], true
	}
	return "", false
}
