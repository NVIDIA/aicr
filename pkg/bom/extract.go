// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	"cmp"

	// go-digest rejects a sha256, sha384 or sha512 digest unless its hash is
	// linked, so linking them here keeps acceptance the same in every binary.
	_ "crypto/sha256"
	_ "crypto/sha512"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unique"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
)

// helmTemplatePlaceholder replaces Go-template directives ({{...}}) before
// YAML parsing. Files under recipes/components/*/manifests/ are sometimes
// Helm-template-shaped (the bundler processes them as chart templates), so
// raw YAML parsing would fail on the bare directives.
const (
	helmTemplatePlaceholder = "_aicr_helm_template_"
	imageKey                = "image"
	imageRepositoryKey      = "repository"
	imageTagKey             = "tag"
	imageDigestKey          = "digest"

	// Container members that pass values to the process.
	keyArgs    = "args"
	keyCommand = "command"
	keyEnv     = "env"

	// Structural sites of operator-built driver images (see driverKindFor).
	kindClusterPolicy    = "ClusterPolicy"
	kindNVIDIADriver     = "NVIDIADriver"
	kindNicClusterPolicy = "NicClusterPolicy"
	keyDriver            = "driver"
	keyGDRCopy           = "gdrcopy"
	keyGDS               = "gds"
	keyVGPUManager       = "vgpuManager"
	keySpec              = "spec"
	keyOFEDDriver        = "ofedDriver"
	keyUsePrecompiled    = "usePrecompiled"
	keyForcePrecompiled  = "forcePrecompiled"
	keyEnabled           = "enabled"
)

var helmTemplateRE = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// stripHelmTemplates pre-processes a YAML document so the parser doesn't
// choke on Go-template directives. Two passes:
//  1. Blank out any line whose non-whitespace content consists entirely of
//     one or more Helm directives (e.g., `  {{- if foo }}`, `  {{- end }}`,
//     `  {{- toYaml . | nindent 4 }}`). These are control-flow scaffolding
//     that produces no YAML node when rendered. The line is kept (empty)
//     rather than deleted so yaml.Node positions — and therefore the
//     line/column reported by descriptor errors — still index the original
//     file.
//  2. On surviving lines, replace inline directives with a placeholder so a
//     value like `key: {{ .Values.x }}` becomes `key: _aicr_helm_template_`
//     instead of breaking YAML parsing. The placeholder is filtered out by
//     isLikelyImage so it never appears as an "image".
func stripHelmTemplates(data []byte) []byte {
	lines := bytes.Split(data, []byte("\n"))
	out := make([][]byte, 0, len(lines))
	for _, l := range lines {
		stripped := helmTemplateRE.ReplaceAll(l, nil)
		if len(bytes.TrimSpace(stripped)) == 0 && bytes.Contains(l, []byte("{{")) {
			out = append(out, nil)
			continue
		}
		out = append(out, helmTemplateRE.ReplaceAll(l, []byte(helmTemplatePlaceholder)))
	}
	return bytes.Join(out, []byte("\n"))
}

// ExtractImagesFromYAML walks every YAML document in data and returns the
// sorted, de-duplicated set of container image references. It recognizes both
// scalar `image:` values and operator-style `image: {name, repository, tag}`
// mappings. Empty or null scalar `image:` values and values still containing an
// unrendered Go template directive are skipped. A recognized structured
// descriptor returns an invalid-request error when a present name or
// repository field is null, empty, or non-scalar, when a tag or digest field
// is non-scalar, or when a registry member is present (which cannot be folded
// into the reference without losing information). A null or empty tag or digest
// follows the Helm appVersion/unpinned idiom and is treated as absent. A
// non-empty digest must be one digestform.IsAccepted accepts and is folded in
// as an @<digest> suffix.
//
// CRD-style siblings (NicClusterPolicy, Skyhook Package) are recognized too:
// an `image` with optional `repository` and `version`, where a `containerSHA`,
// or a `version` that starts with `sha256:`, supplies the digest. That digest
// returns the same invalid-request error when digestform.IsAccepted refuses
// it, or when a digest `version` and a `containerSHA` are both set. A digest
// holding an unresolved Helm value is treated as absent.
//
// A scalar that is itself a serialized YAML document is also recursed into,
// e.g. a ConfigMap data value embedding a whole manifest.
//
// In a mapping with an `image` scalar, set directly or through a YAML merge
// key, each `args` and `command` element, the part after the first "=" in such
// an element that starts with "-", and each `env` entry's `value` is also
// returned when it is a whole image reference with a tag or a digest. Its
// first path segment must be a registry host that contains a "." or is
// "localhost", with an optional port. An env value that a later entry of the
// same name always replaces is skipped. A value tagged with a taint effect,
// such as nvidia.com/gpu:NoSchedule, is not returned. An extended resource and
// quantity such as example.com/foo:1 cannot be told apart from an image and is
// returned.
//
// Operator-built driver descriptors are returned as written in policy, which
// is not a pullable tag; use ExtractImageSetFromYAML and DriverImage.Qualify to
// get the published reference.
//
// Helm template directives ({{ ... }}) are replaced with a placeholder before
// parsing, so files mixing YAML with Helm templates (those under
// recipes/components/*/manifests/ that are processed as chart templates) can
// still be surveyed for static `image:` values.
func ExtractImagesFromYAML(data []byte) ([]string, error) {
	set, err := ExtractImageSetFromYAML(data)
	if err != nil {
		return nil, err
	}
	out := set.Images
	for _, d := range set.Drivers {
		out = append(out, d.Ref)
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// ExtractContainerImagesFromYAML returns the sorted, de-duplicated images of
// the named containers and init containers of the core workload objects in
// data, a render with no template directive left, as manifest.ReadObjects
// reads it. Pass the bytes a deployer applies. An image is returned as written
// less surrounding blanks, even with no tag or registry, since a container's
// image field holds nothing else.
//
// It reads only the pod spec of a Pod, Deployment, StatefulSet, DaemonSet,
// ReplicaSet, ReplicationController, Job or CronJob, in its own API group or
// with no apiVersion, so a reference in a ConfigMap or an env value, or a
// container list in a custom resource or a CRD's schema, is not returned.
//
// It returns the error manifest.ReadObjects returns, and an
// ErrCodeInvalidRequest error for a workload whose apiVersion does not parse,
// whose containers do not decode into a pod spec or that runs a container
// with no image, such as one a value left unset renders, which Kubernetes
// rejects too.
func ExtractContainerImagesFromYAML(data []byte) ([]string, error) {
	objects, err := manifest.ReadObjects(data)
	if err != nil {
		return nil, err
	}
	var images []string
	for _, o := range objects {
		found, err := workloadImages(&unstructured.Unstructured{Object: o})
		if err != nil {
			return nil, err
		}
		images = append(images, found...)
	}
	slices.Sort(images)
	return slices.Compact(images), nil
}

// workloadImages returns the images of the named containers and init
// containers of obj when it is a workload in workloadKinds, less surrounding
// blanks. It returns an ErrCodeInvalidRequest error when its apiVersion does
// not parse, its pod spec is not a mapping, its containers do not decode into
// a pod spec or a named container has no image.
func workloadImages(obj *unstructured.Unstructured) ([]string, error) {
	w, ok := workloadKinds[obj.GetKind()]
	if !ok {
		return nil, nil
	}
	gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse the apiVersion of a "+obj.GetKind(), err)
	}
	if obj.GetAPIVersion() != "" && gv.Group != w.group {
		return nil, nil
	}
	spec, found, err := unstructured.NestedMap(obj.Object, w.podSpec...)
	if err == nil && !found {
		return nil, nil
	}
	var pod corev1.PodSpec
	if err == nil {
		containers := map[string]any{"containers": spec["containers"], "initContainers": spec["initContainers"]}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(containers, &pod)
	}
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode the pod spec of a "+obj.GetKind(), err)
	}
	var images []string
	for _, c := range slices.Concat(pod.InitContainers, pod.Containers) {
		if c.Name == "" {
			continue
		}
		img := strings.TrimSpace(c.Image)
		if img == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"the "+obj.GetKind()+" container "+c.Name+" has no image")
		}
		images = append(images, img)
	}
	return images, nil
}

// workload is a core Kubernetes kind that runs the containers of its pod
// spec, by its API group and the path from the object to that spec.
type workload struct {
	group   string
	podSpec []string
}

// workloadKinds holds the workloads ExtractContainerImagesFromYAML reads, by
// kind.
var workloadKinds = func() map[string]workload {
	const apps, batch = "apps", "batch"
	pod := []string{keySpec}
	template := []string{keySpec, "template", keySpec}
	jobTemplate := slices.Concat([]string{keySpec, "jobTemplate"}, template)
	return map[string]workload{
		"Pod":                   {"", pod},
		"ReplicationController": {"", template},
		"Deployment":            {apps, template},
		"StatefulSet":           {apps, template},
		"DaemonSet":             {apps, template},
		"ReplicaSet":            {apps, template},
		"Job":                   {batch, template},
		"CronJob":               {batch, jobTemplate},
	}
}()

// DriverKind names an operator-built driver image whose tag the operator
// completes on each node: DriverKindGPU (GPU Operator) as
// <version>-<os><osVersion>, DriverKindDOCA (Network Operator OFED driver) as
// <version>-<os><osVersion>-<arch>.
type DriverKind string

// DriverKind values.
const (
	DriverKindGPU  DriverKind = "gpu"
	DriverKindDOCA DriverKind = "doca"
)

// DriverImage is a driver descriptor as written in policy. Ref is the policy
// reference (repository/image:version, or repository/image@sha256:...), not a
// pullable image unless it carries a digest; see Qualify.
type DriverImage struct {
	Kind        DriverKind
	Site        string // chart values key of the descriptor: driver, gdrcopy, gds, vgpuManager (GPU) or ofedDriver (DOCA)
	Ref         string
	Precompiled bool // usePrecompiled (GPU) or forcePrecompiled (DOCA) is true
	Disabled    bool // the descriptor's sibling enabled is false, or a GDRCopy/GDS sidecar of a driver that is off
}

// ImageSet is the result of ExtractImageSetFromYAML.
type ImageSet struct {
	// Images is the sorted, de-duplicated set of image references, excluding
	// Drivers.
	Images []string
	// Drivers lists the driver descriptors, sorted by Ref.
	Drivers []DriverImage
}

// ExtractImageSetFromYAML extracts images as ExtractImagesFromYAML does, but
// keeps driver descriptors apart from the rest. A descriptor is a driver when
// its document kind and parent key match: ClusterPolicy spec.driver,
// spec.gdrcopy, spec.gds and spec.vgpuManager, NVIDIADriver spec, spec.gdrcopy
// and spec.gds (GPU Operator), NicClusterPolicy spec.ofedDriver (Network
// Operator). Those operators append the node OS (and, for DOCA, the
// architecture) to the version, so the descriptor's own reference is not an
// image that exists in the registry. GDRCopy and GDS run as containers of the
// driver pod, so a ClusterPolicy with spec.driver.enabled=false marks them
// Disabled.
func ExtractImageSetFromYAML(data []byte) (ImageSet, error) {
	set, _, _, err := extractImages(data, nil, false)
	return set, err
}

// ExtractImageSitesFromYAML returns the images ExtractImageSetFromYAML lists
// apart from driver descriptors, keyed by the site each is found at. A site
// names the object by apiVersion, kind, namespace and name, then the path of
// keys to the value. An object with a namespace and no name ends in "/", a
// missing apiVersion or kind is written "", and an object with a space, a
// quote or a stray "/" in a field names all four quoted, so no two objects
// share a name. A key with any character other than a letter, digit, "_" or
// "-" is written quoted in brackets. A list element that is an object with a
// kind and metadata is named as object= and its quoted identity, any other by
// its name field when it has one, as name= and the quoted name in brackets
// when the name is not plain or is digits only, and otherwise by its index.
// An object under the items of a List, a document whose kind ends in List and
// that has no name, is named as a document of its own. An image passed in an
// args or command element as --flag=image or -flag=image is named by its flag,
// and any other such element by its index. One template rendered with
// different values gives the same sites when the values change no part of a
// site, such as a name, so two renders can be compared value by value. It
// returns ErrCodeInvalidRequest when the sites, images and keys it keeps
// exceed defaults.MaxImageSiteBytes, the nodes it walks through YAML aliases
// and merge keys exceed defaults.MaxImageSiteAliasVisits, or YAML embedded in
// a scalar nests deeper than defaults.MaxImageSiteEmbeddedDepth.
func ExtractImageSitesFromYAML(data []byte) (map[string]string, error) {
	_, sites, _, err := extractImages(data, newSiteBudget(), false)
	return sites, err
}

// ExtractImageSitesWithListsFromYAML returns what ExtractImageSitesFromYAML
// returns, and for each site placed by position, the lists that place it,
// outermost first. A list element named by its index and an args or command
// element without a flag are placed by index, under the site of their list.
// Objects that share an identity, list elements that share a name or an
// object identity, images that share a site, and images passed under one
// repeated flag or env name are told apart only by an occurrence count, so
// each of them is placed by position, the first included, under the shared
// identity, the list path with the shared name, or the shared site without
// its count. The lists count toward the same budget as the sites.
func ExtractImageSitesWithListsFromYAML(data []byte) (map[string]string, map[string][]string, error) {
	_, sites, lists, err := extractImages(data, newSiteBudget(), true)
	return sites, lists, err
}

// siteBudget counts, for an extraction and the extractions of its embedded
// documents, the bytes of the sites, images and keys they keep against limit,
// and the nodes they walk through a YAML alias or merge key against
// aliasLimit. aliasDepth is the number of aliases and inherited values the
// walk is inside, embedded the number of embedded documents it is inside, and
// tooDeep reports embedded documents nested deeper than
// defaults.MaxImageSiteEmbeddedDepth.
type siteBudget struct {
	used, limit                         int64
	aliasVisits, aliasLimit, aliasDepth int64
	embedded                            int
	tooDeep                             bool
}

// aliasScalarBytes is the length of scalar value that counts as one node when
// the scalar is reached through an alias, so a long scalar used many times
// counts the bytes each use reads.
const aliasScalarBytes = 64

// newSiteBudget returns a budget with the limits from defaults.
func newSiteBudget() *siteBudget {
	return &siteBudget{limit: defaults.MaxImageSiteBytes, aliasLimit: defaults.MaxImageSiteAliasVisits}
}

// scalarCost returns the alias visits a node whose value is s counts, one,
// and one more for every aliasScalarBytes of s.
func scalarCost(s string) int64 {
	return 1 + int64(len(s))/aliasScalarBytes
}

// add counts n alias visits and reports whether b is then past its budget. A
// nil b counts nothing.
func (b *siteBudget) add(n int64) bool {
	if b == nil {
		return false
	}
	b.aliasVisits += n
	return b.exceeded()
}

// charge counts n alias visits and returns the budget's error once b is past
// its budget. A nil b counts nothing.
func (b *siteBudget) charge(n int64) error {
	if b.add(n) {
		return b.err()
	}
	return nil
}

// check returns the budget's error when b is past its budget, and nil
// otherwise. A nil b never is.
func (b *siteBudget) check() error {
	if b.exceeded() {
		return b.err()
	}
	return nil
}

// exceeded reports whether b has gone past any limit. A nil b never has.
func (b *siteBudget) exceeded() bool {
	return b != nil && (b.used > b.limit || b.aliasVisits > b.aliasLimit || b.tooDeep)
}

// chargeAlias counts n as scalarCost of its target's value when n is an
// alias, and returns the budget's error once x is past its budget.
func (x *extraction) chargeAlias(n *yaml.Node) error {
	if n.Kind != yaml.AliasNode || n.Alias == nil {
		return nil
	}
	return x.budget.charge(scalarCost(n.Alias.Value))
}

func (b *siteBudget) err() error {
	if b.tooDeep {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("YAML embedded in a scalar nests more than %d "+
			"levels. Each level is parsed again from the text of the level above", defaults.MaxImageSiteEmbeddedDepth))
	}
	if b.aliasVisits > b.aliasLimit {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("walking image sites visits more than %d "+
			"nodes through YAML aliases and merge keys. Each is walked at each place it is used, so nested "+
			"aliases and merges can expand a render far past its size", b.aliasLimit))
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("image sites exceed %d bytes, counting the keys "+
		"that name documents and list elements. A YAML alias is walked at each place it is used, so nested "+
		"aliases can expand a render into more sites and keys than it has bytes", b.limit))
}

// walkedRoot returns the root of YAML document node, or nil when it has none,
// and whether extractImages walks the document. A document that is one bare
// scalar, such as prose or a config file read as YAML, holds no image, and
// reading it again as embedded YAML would only fold its blank lines one level
// at a time.
func walkedRoot(node *yaml.Node) (*yaml.Node, bool) {
	var root *yaml.Node
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		root = node.Content[0]
	}
	return root, root == nil || root.Kind != yaml.ScalarNode
}

// holdsWalkedDocument reports whether text parses as YAML up to a document
// extractImages walks.
func holdsWalkedDocument(text string) bool {
	walked := false
	// A parse error past a walked document leaves it walked, as extraction
	// walks each document before it parses the next.
	_ = EachYAMLDocument(stripHelmTemplates([]byte(text)), func(node *yaml.Node) error {
		if _, ok := walkedRoot(node); ok {
			walked = true
		}
		return nil
	})
	return walked
}

// extractImages walks data for ExtractImageSetFromYAML and, when budget is
// set, also returns the site of each image, keeping them within budget. When
// withLists is also set, it returns the lists that place each site by
// position, as ExtractImageSitesWithListsFromYAML does.
func extractImages(data []byte, budget *siteBudget, withLists bool) (ImageSet, map[string]string,
	map[string][]string, error) {

	data = stripHelmTemplates(data)
	x := &extraction{
		seen:       map[string]struct{}{},
		containers: map[*yaml.Node]*containerFields{},
		walking:    map[*yaml.Node]bool{},
		scanned:    map[*yaml.Node][]passedImage{},
		embedded:   map[*yaml.Node]*embeddedDocument{},
		members:    map[memberKey]*yaml.Node{},
		driverSet:  map[DriverImage]struct{}{},
		descriptor: map[*yaml.Node]string{},
		elements:   map[*yaml.Node]*passedElement{},
		values:     map[*yaml.Node]*passedElement{},
		nameIDs:    map[*yaml.Node]nameID{},
	}
	if budget != nil {
		x.budget = budget
		x.decoded = map[*yaml.Node]bool{}
		x.sites = map[string]string{}
		x.siteKeys = newKeySet()
		x.documents = newKeySet()
		if withLists {
			x.lists = map[string][]string{}
			x.pending = map[string][]listEntry{}
			x.groups = map[string]*claimGroup{}
		}
	}
	err := EachYAMLDocument(data, func(node *yaml.Node) error {
		root, walked := walkedRoot(node)
		if !walked {
			return nil
		}
		x.enterObject(root)
		return walkForImages(node, "", x)
	})
	if err != nil {
		return ImageSet{}, nil, nil, err
	}
	if x.lists != nil {
		if err := x.resolveLists(); err != nil {
			return ImageSet{}, nil, nil, err
		}
	}
	set := ImageSet{Images: make([]string, 0, len(x.seen)), Drivers: x.drivers}
	for img := range x.seen {
		set.Images = append(set.Images, img)
	}
	sort.Strings(set.Images)
	slices.SortStableFunc(set.Drivers, func(a, b DriverImage) int { return strings.Compare(a.Ref, b.Ref) })
	return set, x.sites, x.lists, nil
}

// objectSite returns the site of a document's root object, or of an item of
// a List, which is its objectIdentity, or "document" when it has none. A count
// is appended when an earlier object took that site. It also returns the
// token of the group of objects that share that identity.
func (x *extraction) objectSite(root *yaml.Node) (string, string) {
	base := x.objectIdentity(root)
	if base == "" {
		base = "document"
	}
	return x.claim(x.documents, "documents", base, func() string { return "documents " + strconv.Quote(base) })
}

// objectIdentity returns the apiVersion and kind of object n followed by its
// namespace and name, as "v1 Pod ns/name", "v1 Pod name", "v1 Pod ns/" or
// "v1 Pod", with "" for an apiVersion or kind n does not set, or "" when n
// sets none of the four. When a field holds a space, a quote, or a "/"
// outside apiVersion, it returns all four quoted instead, so no two objects
// share an identity. Each is read after YAML merge keys apply, as Kubernetes
// reads it.
func (x *extraction) objectIdentity(n *yaml.Node) string {
	metadata := x.member(n, "metadata")
	apiVersion, kind := x.memberScalar(n, "apiVersion"), x.memberScalar(n, "kind")
	namespace, name := x.memberScalar(metadata, "namespace"), x.memberScalar(metadata, "name")
	if apiVersion == "" && kind == "" && namespace == "" && name == "" {
		return ""
	}
	word := func(s, disallowed string) bool {
		return !strings.ContainsFunc(s, unicode.IsSpace) && !strings.ContainsAny(s, disallowed)
	}
	if !word(apiVersion, `"`) || !word(kind, `"/`) || !word(namespace, `"/`) || !word(name, `"/`) {
		return fmt.Sprintf("%q %q %q %q", apiVersion, kind, namespace, name)
	}
	id := cmp.Or(apiVersion, `""`) + " " + cmp.Or(kind, `""`)
	switch {
	case namespace != "":
		id += " " + namespace + "/" + name
	case name != "":
		id += " " + name
	}
	return id
}

// memberKey names one key of one mapping in extraction.members.
type memberKey struct {
	n   *yaml.Node
	key string
}

// member returns the value node of key in mapping n after its YAML merge
// keys apply as Kubernetes applies them, following aliases, or nil. Each merge
// key applies in place, so a later key overrides an earlier one, and in a
// list of merge targets an earlier one overrides a later one.
func (x *extraction) member(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	if n = dealias(n); n.Kind != yaml.MappingNode {
		return nil
	}
	// Each mapping and key is resolved once. A lookup still being resolved
	// reads as nil, so a merge cycle ends.
	mk := memberKey{n, key}
	if v, ok := x.members[mk]; ok {
		return v
	}
	x.members[mk] = nil
	var v *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, val := n.Content[i], n.Content[i+1]
		switch {
		case isMergeKey(k):
			targets := mergeTargets(val)
			for j := len(targets) - 1; j >= 0; j-- {
				// A lookup past the budget stops, and the walk returns the
				// budget's error.
				if x.budget.add(1) {
					break
				}
				if t := x.member(targets[j], key); t != nil {
					v = t
				}
			}
		case dealias(k).Value == key:
			v = dealias(val)
		}
	}
	x.members[mk] = v
	return v
}

// mergeTargets returns the mappings merge key value v names, one or a list.
func mergeTargets(v *yaml.Node) []*yaml.Node {
	if t := dealias(v); t.Kind == yaml.SequenceNode {
		return t.Content
	}
	return []*yaml.Node{v}
}

// memberScalar returns the trimmed scalar value of member key of mapping n,
// or "".
func (x *extraction) memberScalar(n *yaml.Node, key string) string {
	return strings.TrimSpace(scalarValue(x.member(n, key)))
}

// keySet hands out keys that no earlier claim returned.
type keySet struct {
	taken map[string]bool
	// next is the count each base resumes from, so claiming one base n times
	// takes time linear in n.
	next map[string]int
}

func newKeySet() *keySet {
	return &keySet{taken: map[string]bool{}, next: map[string]int{}}
}

// claim returns base, or base with the lowest count from 2 appended that is
// not taken, and takes it.
func (s *keySet) claim(base string) string {
	key := base
	n := max(s.next[base], 2)
	for s.taken[key] {
		key = base + "#" + strconv.Itoa(n)
		n++
	}
	s.next[base] = n
	s.taken[key] = true
	return key
}

// EachYAMLDocument calls fn with each YAML document in data. It returns fn's
// first error unchanged, an ErrCodeInvalidRequest error for a document that
// does not decode, and nil after the last document.
func EachYAMLDocument(data []byte, fn func(*yaml.Node) error) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if stderrors.Is(err, io.EOF) {
				return nil
			}
			return errors.Wrap(errors.ErrCodeInvalidRequest, "decode yaml", err)
		}
		if err := fn(&doc); err != nil {
			return err
		}
	}
}

// extraction accumulates the results of one walk. containers caches
// containerFieldsOf for every mapping resolved so far, and scanned holds what
// containerValueImages found in each mapping it has read, since the walk
// reaches a mapping again through each alias. decoded, when not nil, holds
// each args, command and env sequence a container has decoded, so another
// container that shares one is charged for it. sites, when not nil, maps the
// site of each image to it.
type extraction struct {
	document
	seen       map[string]struct{}
	drivers    []DriverImage
	containers map[*yaml.Node]*containerFields
	decoded    map[*yaml.Node]bool
	embedded   map[*yaml.Node]*embeddedDocument
	walking    map[*yaml.Node]bool
	scanned    map[*yaml.Node][]passedImage
	sites      map[string]string
	lists      map[string][]string
	pending    map[string][]listEntry
	groups     map[string]*claimGroup
	siteKeys   *keySet
	documents  *keySet
	members    map[memberKey]*yaml.Node
	budget     *siteBudget
	scopes     int
	driverSet  map[DriverImage]struct{}
	descriptor map[*yaml.Node]string
	elements   map[*yaml.Node]*passedElement
	values     map[*yaml.Node]*passedElement
	nameIDs    map[*yaml.Node]nameID
}

// document is the state of the document or List item being walked. kind is
// its `kind`, and driverOff reports that it is a ClusterPolicy with
// spec.driver.enabled=false. root is its root object, envelope reports that it
// is a List envelope, and listItems is the envelope's items sequence while the
// walk is entering it. path, when sites are kept, holds the document's site
// and the keys from it to the node being walked.
type document struct {
	kind      string
	driverOff bool
	root      *yaml.Node
	envelope  bool
	listItems *yaml.Node
	path      []pathSegment
}

// pathSegment is one key of the path of the node being walked, with the token
// of the group that claimed it and the list it names an element of. index
// reports that the key names a list element by its index.
type pathSegment struct {
	key, group string
	list       *listSite
	index      bool
}

// listSite is the site of a list being walked, made the first time a site
// below it needs it.
type listSite struct {
	site string
}

// add records img, found at leaf below the node being walked.
func (x *extraction) add(img, leaf string) {
	x.seen[img] = struct{}{}
	if x.sites != nil {
		site := x.site(leaf)
		x.record(site, img, x.pathEntries(site))
	}
}

// addMappings records the image each structured descriptor in mappings
// names, at the key of the same index in keys. Each descriptor is read once
// however many aliases reach it. It returns a descriptor's
// error, or the budget's error as soon as a site takes x past its budget.
func (x *extraction) addMappings(mappings, keys []*yaml.Node) error {
	for i, m := range mappings {
		mapped, ok := x.descriptor[dealias(m)]
		if !ok {
			effective, err := x.effectiveMapping(m)
			if err != nil {
				return err
			}
			if mapped, err = imageReferenceFromMapping(effective); err != nil {
				return err
			}
			x.descriptor[dealias(m)] = mapped
		}
		if isLikelyImage(mapped) {
			x.add(mapped, pathKey(dealias(keys[i]).Value))
			if err := x.budget.check(); err != nil {
				return err
			}
		}
	}
	return nil
}

// visit counts node n when the walk enters it inside an alias or inherited
// value, with one more for every aliasScalarBytes of a scalar's value, and
// returns the budget's error once x is past its budget.
func (x *extraction) visit(n *yaml.Node) error {
	if x.budget != nil && x.budget.aliasDepth > 0 {
		return x.budget.charge(scalarCost(n.Value))
	}
	return x.budget.check()
}

// addPassed records the images container mapping n passes to its process. It
// returns the budget's error as soon as a site takes x past its budget.
func (x *extraction) addPassed(n *yaml.Node) error {
	passed, err := containerValueImages(n, x)
	if err != nil {
		return err
	}
	for _, p := range passed {
		x.seen[p.image] = struct{}{}
		if x.sites == nil {
			continue
		}
		leaf := p.leaf()
		site := x.site(leaf)
		entries := x.pathEntries(site)
		// site ends with leaf, which starts with the field and then its element
		// key, so each list's site is a prefix of site.
		field := len(site) - len(leaf) + len(p.field)
		switch {
		case x.lists != nil && p.name == "":
			entries = append(entries, listEntry{list: site[:field]})
		case x.lists != nil && p.repeated:
			// The elements of one repeated flag or env name are told apart by
			// their occurrence, so its images are placed by position under the
			// unsuffixed site.
			entries = append(entries, listEntry{list: site[:field+len(elementKey(p.name, p.index))]})
		}
		x.record(site, p.image, entries)
		if err := x.budget.check(); err != nil {
			return err
		}
	}
	return nil
}

// record maps site to img, with a count appended to a site already taken, so
// no image replaces another. The lists in entries are charged where they are
// made, since most share the bytes of a site.
func (x *extraction) record(site, img string, entries []listEntry) {
	key, group := x.claim(x.siteKeys, "sites", site, func() string { return site })
	x.sites[key] = img
	x.budget.used += int64(len(img))
	if x.lists != nil {
		x.pending[key] = append(entries, listEntry{group: group})
		x.budget.used += int64(len(entries)+1) * listEntrySize
	}
}

// listEntrySize is what record charges for each listEntry it keeps, two
// string headers on a 64-bit platform.
const listEntrySize = 32

// listEntry is one list that can place a site by position. list is the site
// of a list that names an element of the site's path by index. group is the
// token of a key claimed by occurrence, which places the site by position
// only when it is claimed more than once.
type listEntry struct {
	list, group string
}

// claimGroup counts the claims of one base key. Its label is made by label
// the first time a site places it, and kept in text. token is its key in the
// extraction's groups, made and charged once.
type claimGroup struct {
	label func() string
	text  string
	token string
	count int
}

// claim claims base from keys, charging the key to the budget, and, when x
// keeps lists, counts the claim in the group of kind and base, whose label is
// made by label the first time. It returns the key and the group's token,
// which is empty when x keeps no lists.
func (x *extraction) claim(keys *keySet, kind, base string, label func() string) (string, string) {
	key := keys.claim(base)
	x.budget.used += int64(len(key))
	return key, x.countGroup(kind, base, label)
}

// countGroup counts one member in the group of kind and base, labeled by
// label, and returns the group's token, the same string for every claim. It
// returns "" when x keeps no lists.
func (x *extraction) countGroup(kind, base string, label func() string) string {
	if x.lists == nil {
		return ""
	}
	g := x.groups[kind+"\x00"+base]
	if g == nil {
		token := kind + "\x00" + base
		g = &claimGroup{label: label, token: token}
		x.groups[token] = g
		x.budget.used += int64(len(token))
	}
	g.count++
	return g.token
}

// pathEntries returns the lists that can place the node being walked by
// position, outermost first, or nil when x keeps no lists. site starts with
// the site of the node being walked, and each list's site is taken from it,
// so a long path is not copied for each list on it. Each list's site is
// charged once, when it is taken.
func (x *extraction) pathEntries(site string) []listEntry {
	if x.lists == nil {
		return nil
	}
	var entries []listEntry
	// end is the length of the site of x.path[:k], which site starts with.
	end := len(x.path[0].key) + 1
	for k, p := range x.path {
		if p.list != nil && p.list.site == "" {
			p.list.site = site[:end]
			x.budget.used += int64(end)
		}
		if k > 1 && !strings.HasPrefix(p.key, "[") {
			end++
		}
		if k > 0 {
			end += len(p.key)
		}
		switch {
		case p.index:
			entries = append(entries, listEntry{list: p.list.site})
		case p.group != "":
			entries = append(entries, listEntry{group: p.group})
		}
	}
	return entries
}

// resolveLists sets x.lists from the entries each site recorded, keeping a
// group only when its key was claimed more than once. Every claimant of such
// a key, the first included, is then placed by position. It returns the
// budget's error once the group labels it makes take x past its budget.
func (x *extraction) resolveLists() error {
	for key, entries := range x.pending {
		var lists []string
		for _, e := range entries {
			switch {
			case e.list != "":
				lists = append(lists, e.list)
			case e.group != "" && x.groups[e.group].count > 1:
				g := x.groups[e.group]
				if g.label != nil {
					g.text, g.label = g.label(), nil
					x.budget.used += int64(len(g.text))
					if err := x.budget.check(); err != nil {
						return err
					}
				}
				lists = append(lists, g.text)
			}
		}
		if len(lists) > 0 {
			x.lists[key] = lists
		}
	}
	return x.budget.check()
}

// site returns the site of leaf below the node being walked, or of that node
// when leaf is empty. A list element joins its key without a dot.
func (x *extraction) site(leaf string) string {
	var b strings.Builder
	b.WriteString(x.path[0].key)
	b.WriteString(":")
	join := func(p string, first bool) {
		if !first && !strings.HasPrefix(p, "[") {
			b.WriteString(".")
		}
		b.WriteString(p)
	}
	for i, p := range x.path[1:] {
		join(p.key, i == 0)
	}
	if leaf != "" {
		join(leaf, len(x.path) == 1)
	}
	return b.String()
}

// push adds s to the path of the node being walked when sites are kept, and
// returns the function that removes it.
func (x *extraction) push(s pathSegment) func() {
	if x.sites == nil {
		return func() {}
	}
	x.path = append(x.path, s)
	return func() { x.path = x.path[:len(x.path)-1] }
}

func (x *extraction) addDriver(d DriverImage) {
	if _, ok := x.driverSet[d]; !ok {
		x.driverSet[d] = struct{}{}
		x.drivers = append(x.drivers, d)
	}
}

// mappingValue returns the value node of key in mapping n, following an
// alias, or nil.
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	if n = dealias(n); n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != key {
			continue
		}
		return dealias(n.Content[i+1])
	}
	return nil
}

// dealias returns the node alias n refers to, or n when it is nil or not an
// alias.
func dealias(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode && n.Alias != nil {
		return n.Alias
	}
	return n
}

// mappingScalar returns the trimmed scalar value of key in mapping n, or "".
func mappingScalar(n *yaml.Node, key string) string {
	if v := mappingValue(n, key); v != nil && v.Kind == yaml.ScalarNode && v.Tag != yamlNullTag {
		return strings.TrimSpace(v.Value)
	}
	return ""
}

// clusterPolicyDriverOff reports whether ClusterPolicy object n sets
// spec.driver.enabled to false, read after YAML merge keys apply.
func (x *extraction) clusterPolicyDriverOff(n *yaml.Node) bool {
	driver := x.member(x.member(n, keySpec), keyDriver)
	return driver != nil && strings.EqualFold(x.memberScalar(driver, keyEnabled), "false")
}

// driverKindFor reports whether a descriptor under parentKey in a document of
// the given kind is an operator-built driver image, and which chart values key
// (site) it is written under. The GPU Operator completes the GDRCopy, GDS and
// vGPU Manager tags with the node OS exactly as it does the driver tag.
func driverKindFor(kind, parentKey string) (driverKind DriverKind, site string, ok bool) {
	switch kind {
	case kindClusterPolicy:
		switch parentKey {
		case keyDriver, keyGDRCopy, keyGDS, keyVGPUManager:
			return DriverKindGPU, parentKey, true
		}
	case kindNVIDIADriver:
		switch parentKey {
		case keySpec:
			return DriverKindGPU, keyDriver, true
		case keyGDRCopy, keyGDS:
			return DriverKindGPU, parentKey, true
		}
	case kindNicClusterPolicy:
		if parentKey == keyOFEDDriver {
			return DriverKindDOCA, keyOFEDDriver, true
		}
	}
	return "", "", false
}

func walkForImages(n *yaml.Node, parentKey string, x *extraction) error {
	if n == nil {
		return nil
	}
	if err := x.visit(n); err != nil {
		return err
	}
	if n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode {
		// A node the walk is already inside, reached again through an alias
		// or a merge, adds nothing, so walking it again would only recurse.
		if x.walking[n] {
			return nil
		}
		x.walking[n] = true
		defer delete(x.walking, n)
	}
	switch n.Kind {
	case yaml.MappingNode:
		entries, err := x.effectiveContent(n)
		if err != nil {
			return err
		}
		// First pass: collect sibling scalars for `image`, `repository`,
		// `version`, and `containerSHA` so we can recognize the CRD-style
		// pattern used by NicClusterPolicy, Skyhook, and similar operators
		// where these fields are siblings (not concatenated into a single
		// `image:` value). Without this, the bare `image: doca-driver` part
		// looks like an untagged image when in fact `repository` and
		// `version` siblings carry the registry and tag. A sibling
		// `containerSHA` (Skyhook Package CRD; ghcr.io/nvidia/nodewright),
		// or a `version` that is itself a digest (NicClusterPolicy),
		// supplies the OCI digest and is folded in as `@<sha>`.
		var (
			imgScalar, repoScalar, verScalar, shaScalar string
			verNode, shaNode                            *yaml.Node
			imgMappings, imgMappingKeys                 []*yaml.Node
		)
		for _, e := range entries {
			// A key is read as the text it resolves to, as YAML and merge
			// precedence read it, not by an alias's anchor name.
			k, v := e.k, e.v
			key, target := dealias(k).Value, dealias(v)
			if isStructuredImageKey(key) && target.Kind == yaml.MappingNode {
				imgMappings = append(imgMappings, target)
				imgMappingKeys = append(imgMappingKeys, k)
				continue
			}
			// A YAML null is an absent field, while the quoted string "null"
			// is still a value.
			if target.Kind != yaml.ScalarNode || target.Tag == yamlNullTag {
				continue
			}
			switch key {
			case imageKey:
				imgScalar = strings.TrimSpace(target.Value)
			case imageRepositoryKey:
				repoScalar = strings.TrimSpace(target.Value)
			case "version":
				verScalar, verNode = strings.TrimSpace(target.Value), target
			case "containerSHA":
				shaScalar, shaNode = strings.TrimSpace(target.Value), target
			}
		}
		if err := x.addMappings(imgMappings, imgMappingKeys); err != nil {
			return err
		}
		if imgScalar != "" {
			digestField, digest, digestNode := "containerSHA", shaScalar, shaNode
			// NicClusterPolicy also takes a digest in place of the tag:
			// network-operator renders `version: sha256:<hex>` as
			// <repository>/<image>@sha256:<hex> (the OFED driver from 25.10).
			if strings.HasPrefix(verScalar, "sha256:") {
				if shaScalar != "" {
					return invalidDescriptorMember("version", verNode, "is a digest while containerSHA is also set")
				}
				digestField, digest, digestNode, verScalar = "version", verScalar, verNode, ""
			}
			combined := combineCRDTriplet(imgScalar, repoScalar, verScalar)
			withDigest, err := appendCRDDigest(combined, digestField, digest, digestNode)
			if err != nil {
				return err
			}
			if isLikelyImage(withDigest) {
				if driverKind, site, ok := driverKindFor(x.kind, parentKey); ok {
					x.addDriver(newDriverImage(driverKind, site, withDigest, entriesNode(entries), x.driverOff))
				} else {
					x.add(withDigest, imageKey)
				}
			}
		}
		if err := x.addPassed(n); err != nil {
			return err
		}

		// Second pass: recurse into every value to catch image references
		// nested deeper in the document.
		for _, e := range entries {
			if err := x.walkMapValue(e.k, e.v, e.inherited, n == x.root); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		return walkSequence(n, parentKey, x)
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := walkForImages(c, parentKey, x); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		// Follow the anchor target so an `image:` value reached via *alias
		// is still surveyed. Rare in K8s manifests but cheap to handle.
		if err := x.budget.charge(1); err != nil {
			return err
		}
		if x.budget != nil {
			x.budget.aliasDepth++
			defer func() { x.budget.aliasDepth-- }()
		}
		return walkForImages(n.Alias, parentKey, x)
	case yaml.ScalarNode:
		return walkEmbeddedYAMLScalar(n, x)
	}
	return nil
}

// walkEmbeddedYAMLScalar recurses into n if its value is itself a
// serialized YAML document, merging any images and drivers found into x. It
// returns nil, not an error, when n's value isn't valid YAML (a script, a
// certificate). An invalid image descriptor inside a real embedded document,
// or the budget's error while reading it, still returns an error. The
// embedded document is walked with its own kind, and read once however many
// aliases reach n.
func walkEmbeddedYAMLScalar(n *yaml.Node, x *extraction) error {
	e, ok := x.embedded[n]
	if !ok && !strings.Contains(n.Value, "\n") {
		x.embedded[n] = nil
		return nil
	}
	if !ok {
		var used int64
		if x.budget != nil {
			if x.budget.embedded >= defaults.MaxImageSiteEmbeddedDepth {
				// Text that holds no document to walk, such as prose or a
				// script, nests no YAML deeper.
				if !holdsWalkedDocument(n.Value) {
					x.embedded[n] = nil
					return nil
				}
				x.budget.tooDeep = true
				return x.budget.err()
			}
			used = x.budget.used
			x.budget.embedded++
		}
		set, sites, lists, err := extractImages([]byte(n.Value), x.budget, x.lists != nil)
		if x.budget != nil {
			x.budget.embedded--
		}
		if err != nil && (IsInvalidStructuredImageDescriptor(err) || x.budget.exceeded()) {
			return err
		}
		// The sites kept are charged again below, under the outer site.
		if x.budget != nil {
			x.budget.used = used
		}
		if err == nil {
			e = &embeddedDocument{sites: sites, lists: lists}
			for _, img := range set.Images {
				x.seen[img] = struct{}{}
			}
			for _, d := range set.Drivers {
				x.addDriver(d)
			}
		}
		x.embedded[n] = e
	}
	if e == nil || x.sites == nil || len(e.sites) == 0 {
		return nil
	}
	prefix := x.site("") + "|"
	outer := x.pathEntries(prefix)
	for _, site := range slices.Sorted(maps.Keys(e.sites)) {
		composed := prefix + site
		entries := slices.Clone(outer)
		for _, l := range e.lists[site] {
			if strings.HasPrefix(site, l) {
				entries = append(entries, listEntry{list: composed[:len(prefix)+len(l)]})
				continue
			}
			// Any other list is a group's label, copied once its bytes fit.
			x.budget.used += int64(len(prefix) + len(l))
			if err := x.budget.check(); err != nil {
				return err
			}
			entries = append(entries, listEntry{list: prefix + l})
		}
		x.record(composed, e.sites[site], entries)
		if err := x.budget.check(); err != nil {
			return err
		}
	}
	return nil
}

// entriesNode returns a mapping node holding entries in order, each key the
// node it resolves to, so a lookup by key text finds an aliased key.
func entriesNode(entries []mapEntry) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Content: make([]*yaml.Node, 0, 2*len(entries))}
	for _, e := range entries {
		n.Content = append(n.Content, dealias(e.k), e.v)
	}
	return n
}

// effectiveMapping returns mapping n as Kubernetes reads it once its YAML
// merge keys apply and its alias keys resolve, or n itself when it has
// neither. It returns the budget's error once reading the merges takes x past
// its budget.
func (x *extraction) effectiveMapping(n *yaml.Node) (*yaml.Node, error) {
	if !hasMergeKey(n) && !hasKey(n, func(k *yaml.Node) bool { return k.Kind == yaml.AliasNode }) {
		return n, nil
	}
	entries, err := x.effectiveContent(n)
	if err != nil {
		return nil, err
	}
	return entriesNode(entries), nil
}

// hasMergeKey reports whether mapping n has a YAML merge key.
func hasMergeKey(n *yaml.Node) bool {
	return hasKey(n, isMergeKey)
}

// isMergeKey reports whether mapping key k is a YAML merge key, a "<<" scalar
// that is tagged !!merge or is plain with no tag or the tag !. As Kubernetes
// reads them, any other "<<", such as a quoted one or one tagged !!str, an
// alias of a merge key, and other text tagged !!merge are string keys. Two
// keys are read the other way, since yaml.v3 parses each as a key Kubernetes
// reads differently. ! "<<", which Kubernetes merges, parses as "<<", and
// !<!!merge> <<, which it does not merge, parses as !!merge <<.
func isMergeKey(k *yaml.Node) bool {
	// An alias's Value is its anchor name, which the parser never reads as "<<".
	return k.Value == "<<" && k.ShortTag() == yamlMergeTag
}

// hasKey reports whether a key of mapping n, not a value, satisfies match.
func hasKey(n *yaml.Node, match func(*yaml.Node) bool) bool {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if match(n.Content[i]) {
			return true
		}
	}
	return false
}

// mapEntry is one key and value of a mapping as Kubernetes reads it, with
// whether a merge key brought it in.
type mapEntry struct {
	k, v      *yaml.Node
	inherited bool
}

// effectiveContent returns the entries of mapping n as Kubernetes reads it
// once its YAML merge keys apply. Each merge key applies in place, so a later
// key overrides an earlier one, and in a list of merge targets an earlier one
// overrides a later one. A mapping without a merge key keeps all its entries.
// For a mapping with a merge key and a budget, each merge target and each
// alias key counts as an alias visit, as does every key of a merge target or
// of a mapping walked inside an alias, with one more for every
// aliasScalarBytes of the key, and effectiveContent returns the budget's error
// once x is past its budget.
func (x *extraction) effectiveContent(n *yaml.Node) ([]mapEntry, error) {
	if !hasMergeKey(n) {
		entries := make([]mapEntry, 0, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			entries = append(entries, mapEntry{k: n.Content[i], v: n.Content[i+1]})
		}
		return entries, nil
	}
	var order []string
	byKey := map[string]mapEntry{}
	merging := map[*yaml.Node]bool{}
	aliased := x.budget != nil && x.budget.aliasDepth > 0
	charge := func(inherited bool, k *yaml.Node) error {
		switch {
		case k.Kind == yaml.AliasNode:
			return x.chargeAlias(k)
		case inherited || aliased:
			return x.budget.charge(scalarCost(k.Value))
		}
		return nil
	}
	var apply func(m *yaml.Node, inherited bool) error
	apply = func(m *yaml.Node, inherited bool) error {
		if err := charge(inherited, m); err != nil {
			return err
		}
		// A target already being applied is skipped, which ends a cycle.
		if m = dealias(m); m.Kind != yaml.MappingNode || merging[m] {
			return nil
		}
		merging[m] = true
		defer delete(merging, m)
		for i := 0; i+1 < len(m.Content); i += 2 {
			if err := charge(inherited, m.Content[i]); err != nil {
				return err
			}
			k := dealias(m.Content[i])
			if isMergeKey(m.Content[i]) {
				targets := mergeTargets(m.Content[i+1])
				for j := len(targets) - 1; j >= 0; j-- {
					if err := apply(targets[j], true); err != nil {
						return err
					}
				}
				continue
			}
			if _, ok := byKey[k.Value]; !ok {
				order = append(order, k.Value)
			}
			byKey[k.Value] = mapEntry{k: m.Content[i], v: m.Content[i+1], inherited: inherited}
		}
		return nil
	}
	if err := apply(n, false); err != nil {
		return nil, err
	}
	entries := make([]mapEntry, 0, len(order))
	for _, key := range order {
		entries = append(entries, byKey[key])
	}
	return entries, nil
}

// walkMapValue walks value v of mapping key k, naming the path by the key it
// resolves to, as YAML reads it, not by an alias's anchor name. An inherited
// value, one a merge key brings in, is walked as through an alias, so the
// budget counts each walk of it. The items of a List envelope's root are
// marked for walkSequence to walk as objects.
func (x *extraction) walkMapValue(k, v *yaml.Node, inherited, atRoot bool) error {
	if inherited && x.budget != nil {
		x.budget.aliasDepth++
		defer func() { x.budget.aliasDepth-- }()
	}
	if k.Kind == yaml.AliasNode {
		if err := x.chargeAlias(k); err != nil {
			return err
		}
	} else if err := x.visit(k); err != nil {
		return err
	}
	key := dealias(k).Value
	if atRoot && x.envelope && key == "items" {
		x.listItems = dealias(v)
		defer func() { x.listItems = nil }()
	}
	if x.sites != nil {
		pop := x.push(pathSegment{key: pathKey(key)})
		defer pop()
	}
	return walkForImages(v, key, x)
}

// enterObject makes object n, which may be nil, the document being walked and
// returns the function that restores the walk's state.
func (x *extraction) enterObject(n *yaml.Node) func() {
	saved := x.document
	x.document = document{kind: x.memberScalar(n, "kind"), root: dealias(n), envelope: x.isListEnvelope(n)}
	x.driverOff = x.kind == kindClusterPolicy && x.clusterPolicyDriverOff(n)
	if x.sites != nil {
		site, group := x.objectSite(n)
		x.path = []pathSegment{{key: site, group: group}}
	}
	return func() { x.document = saved }
}

// walkSequence walks each element of list n, naming it in the path by
// sequenceElement with a count appended to a key an earlier element took. An
// item of a List envelope that is an object, or a List without metadata, is
// walked as a document, with a site and driver dispatch of its own, so it
// does not depend on the List or its place in the output. Any other item,
// such as a record in a custom resource whose kind ends in List, is named as
// any list element is.
func walkSequence(n *yaml.Node, parentKey string, x *extraction) error {
	items := n == x.listItems
	if items {
		x.listItems = nil
	}
	if len(n.Content) == 0 {
		return nil
	}
	var keys *keySet
	var list *listSite
	var scope string
	if x.sites != nil {
		keys, list = newKeySet(), &listSite{}
	}
	if x.lists != nil {
		scope = "list " + strconv.Itoa(x.scopes)
		x.scopes++
	}
	for i, c := range n.Content {
		pop := func() {}
		switch {
		case items && (x.isObject(c) || x.isListEnvelope(c)):
			pop = x.enterObject(c)
		case x.sites != nil:
			base, index := x.sequenceElement(c, i)
			key, group := x.claim(keys, scope, base, func() string { return list.site + base })
			pop = x.push(pathSegment{key: key, group: group, list: list, index: index})
		}
		err := walkForImages(c, parentKey, x)
		pop()
		if err != nil {
			return err
		}
	}
	return nil
}

// sequenceElement returns the path key of element c at index i of a list, and
// reports whether the key is the index. An object with a kind and metadata is
// keyed by object= and its quoted identity. Any other element is keyed by its
// name field when it has one, and otherwise by its index. Each field is read
// after YAML merge keys apply.
func (x *extraction) sequenceElement(c *yaml.Node, i int) (string, bool) {
	if x.isObject(c) {
		return "[object=" + strconv.Quote(x.objectIdentity(c)) + "]", false
	}
	name := x.memberScalar(c, "name")
	return elementKey(name, i), name == ""
}

// isListEnvelope reports whether document root n is a Kubernetes List, such
// as a List or a PodList, whose kind ends in List and that has no
// metadata.name.
func (x *extraction) isListEnvelope(n *yaml.Node) bool {
	return strings.HasSuffix(x.memberScalar(n, "kind"), "List") &&
		x.memberScalar(x.member(n, "metadata"), "name") == ""
}

// isObject reports whether list element c is a Kubernetes object, with a
// kind and metadata after YAML merge keys apply.
func (x *extraction) isObject(c *yaml.Node) bool {
	return x.memberScalar(c, "kind") != "" && x.member(c, "metadata") != nil
}

// elementKey returns the path key of a list element named name at index i,
// which is [name], or [name="name"] when the name is not plain or is digits
// only, or [i] when name is empty.
func elementKey(name string, i int) string {
	switch {
	case name == "":
		return "[" + strconv.Itoa(i) + "]"
	case plainKey(name) && strings.ContainsFunc(name, func(r rune) bool { return r < '0' || r > '9' }):
		return "[" + name + "]"
	}
	return "[name=" + strconv.Quote(name) + "]"
}

// pathKey returns map key k as a path key, k itself when it is plain, and
// otherwise k quoted in brackets.
func pathKey(k string) string {
	if plainKey(k) {
		return k
	}
	return "[" + strconv.Quote(k) + "]"
}

// plainKey reports whether k is non-empty and holds only letters, digits, "_"
// and "-".
func plainKey(k string) bool {
	return k != "" && !strings.ContainsFunc(k, func(r rune) bool {
		return r != '_' && r != '-' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	})
}

// newDriverImage builds the DriverImage for the CRD-style mapping n found at
// site. driverOff marks the GDRCopy and GDS sidecars Disabled, because they
// are containers of a driver pod that is not deployed.
func newDriverImage(kind DriverKind, site, ref string, n *yaml.Node, driverOff bool) DriverImage {
	precompiledKey := keyUsePrecompiled
	if kind == DriverKindDOCA {
		precompiledKey = keyForcePrecompiled
	}
	return DriverImage{
		Kind:        kind,
		Site:        site,
		Ref:         ref,
		Precompiled: strings.EqualFold(mappingScalar(n, precompiledKey), "true"),
		Disabled: strings.EqualFold(mappingScalar(n, keyEnabled), "false") ||
			(driverOff && (site == keyGDRCopy || site == keyGDS)),
	}
}

// isStructuredImageKey allowlists mapping-valued image descriptor keys known
// to be consumed as container images. Matching every *Image key would risk
// inventorying chart metadata or templates that never become workloads.
func isStructuredImageKey(key string) bool {
	return key == imageKey || key == "scalingPodImage"
}

// imageReferenceFromMapping recognizes the image descriptor shape used by
// operator-managed workloads such as KAI Scheduler:
//
//	image:
//	  name: binder
//	  repository: ghcr.io/kai-scheduler/kai-scheduler
//	  tag: v0.14.1
//
// It also handles the digest-pinned form used by Helm charts that separate
// repository, tag, and digest into sibling fields (e.g., Bitnami-style):
//
//	image:
//	  repository: docker.io/library/postgres
//	  tag: "17.4"
//	  digest: sha256:304ab813518754228f9f792f79d6da36359b82d8ecf418096c636725f8c930ad
//
// Some charts omit name because repository already carries the full image
// path. In that form, repository becomes the image name before tag is
// appended. A present name or repository must be a non-null, non-empty
// scalar. A null or empty tag is the Helm idiom for "default to the chart
// appVersion" and is treated like an absent tag. A present digest is appended
// as @<digest> so the extracted reference is fully pinned. A present registry
// member is rejected because dropping it would resolve to the wrong registry.
// Other members (pullPolicy, pullSecrets, ...) do not affect reference
// identity and are ignored.
func imageReferenceFromMapping(n *yaml.Node) (string, error) {
	var name, repository, tag, digest string
	var namePresent bool
	var digestNode *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		switch key.Value {
		case "name", imageRepositoryKey, imageTagKey, imageDigestKey:
		case "registry":
			return "", errors.Wrap(
				errors.ErrCodeInvalidRequest,
				"invalid image descriptor member",
				&invalidStructuredImageDescriptorError{
					field:  key.Value,
					line:   key.Line,
					column: key.Column,
					reason: "is not combined into the extracted reference; fold it into repository",
				},
			)
		default:
			continue
		}

		scalar, ok := nonNullImageMappingScalar(value)
		if !ok {
			if (key.Value == imageTagKey || key.Value == imageDigestKey) && isNullOrEmptyScalar(value) {
				// tag: "" / tag: null — the Helm "use appVersion" idiom.
				// digest: "" / digest: null — unpinned default in charts
				// that optionally carry a digest pin.
				// Treat both as absent rather than failing the whole survey.
				continue
			}
			return "", errors.Wrap(
				errors.ErrCodeInvalidRequest,
				"invalid image descriptor member",
				&invalidStructuredImageDescriptorError{
					field:  key.Value,
					line:   value.Line,
					column: value.Column,
					reason: "must be a non-null, non-empty scalar",
				},
			)
		}
		switch key.Value {
		case "name":
			namePresent = true
			name = scalar
		case imageRepositoryKey:
			repository = scalar
		case imageTagKey:
			tag = scalar
		case imageDigestKey:
			digest = scalar
			digestNode = value
		}
	}
	if !namePresent {
		// combineCRDTriplet trims a trailing slash from repository only
		// when it is prepended to a separate name, so trim here before
		// repository itself becomes the name.
		name = strings.TrimRight(repository, "/")
		repository = ""
	}
	if name == "" {
		return "", nil
	}
	ref := combineCRDTriplet(name, repository, tag)
	if digest == "" || strings.Contains(ref, "@") {
		return ref, nil
	}
	if !digestform.IsAccepted(digest) {
		return "", errors.Wrap(
			errors.ErrCodeInvalidRequest,
			"invalid image descriptor member",
			&invalidStructuredImageDescriptorError{
				field:  imageDigestKey,
				line:   digestNode.Line,
				column: digestNode.Column,
				reason: fmt.Sprintf("must be a digest such as sha256:<64 lowercase hex chars>, got %q", digest),
			},
		)
	}
	return ref + "@" + digest, nil
}

const (
	yamlNullTag  = "!!null"
	yamlMergeTag = "!!merge"
)

func nonNullImageMappingScalar(n *yaml.Node) (string, bool) {
	n = dealias(n)
	if n.Kind != yaml.ScalarNode || n.Tag == yamlNullTag {
		return "", false
	}
	value := strings.TrimSpace(n.Value)
	return value, value != ""
}

// isNullOrEmptyScalar reports whether n is a null or empty-string scalar —
// the shapes a Helm chart's `tag: ""` appVersion default renders to. A
// non-scalar node is not covered; that stays a descriptor error.
func isNullOrEmptyScalar(n *yaml.Node) bool {
	n = dealias(n)
	return n.Kind == yaml.ScalarNode &&
		(n.Tag == yamlNullTag || strings.TrimSpace(n.Value) == "")
}

type invalidStructuredImageDescriptorError struct {
	field  string
	line   int
	column int
	reason string
}

func (e *invalidStructuredImageDescriptorError) Error() string {
	return fmt.Sprintf(
		"field %q at line %d, column %d %s",
		e.field,
		e.line,
		e.column,
		e.reason,
	)
}

// IsInvalidStructuredImageDescriptor reports whether err was caused by a
// malformed member of a recognized image descriptor: in a mapping-valued
// descriptor, a name, repository, or tag field that was present but null,
// empty, or non-scalar, or a malformed digest; among CRD-style siblings, a
// `containerSHA` or digest `version` that digestform.IsAccepted refuses, or
// both set together.
func IsInvalidStructuredImageDescriptor(err error) bool {
	var target *invalidStructuredImageDescriptorError
	return stderrors.As(err, &target)
}

// combineCRDTriplet builds a fully-qualified image reference from
// sibling `image`, `repository`, and `version` scalars in a CRD-style
// mapping (e.g., NicClusterPolicy, Skyhook Package). Behavior:
//
//   - If `image` already starts with a registry host (its first path
//     segment contains "." or ":" or is "localhost"), it is treated as
//     fully qualified and `repository` is ignored.
//   - Otherwise `repository` is prepended — even when `image` itself
//     contains slashes (e.g., `image: nvidia/mellanox/doca-driver` with
//     `repository: nvcr.io`) — so the registry information is preserved.
//   - `version` is appended as a tag when the result does not already
//     carry one.
//
// Returns the combined ref, or the original `image` value if no
// combination is applicable.
func combineCRDTriplet(image, repository, version string) string {
	out := image
	if repository != "" {
		first, _, hasSlash := strings.Cut(image, "/")
		if !hasSlash || !isRegistryHost(first) {
			out = strings.TrimRight(repository, "/") + "/" + strings.TrimLeft(image, "/")
		}
	}
	hasTag := false
	if i := strings.LastIndex(out, ":"); i >= 0 && !strings.Contains(out[i+1:], "/") {
		hasTag = true
	}
	if version != "" && !hasTag && !strings.Contains(out, "@") {
		out = out + ":" + version
	}
	return out
}

// appendCRDDigest folds a digest carried in a sibling CRD field onto a
// CRD-style combined image ref as an `@<digest>` suffix. field names the
// sibling it came from: `containerSHA` (Skyhook Package CRD) or `version`
// (NicClusterPolicy, which accepts a digest in place of the tag), and node is
// that field's value. Neither CRD splices the digest into the `image` value,
// so the extractor has to merge them.
//
// Behavior:
//   - Empty `digest`, or one holding an unresolved Helm value (the
//     stripHelmTemplates placeholder) → returned image unchanged; the
//     digest is filled in at render time, so there is nothing to check.
//   - digestform.IsAccepted refuses digest → an
//     invalidStructuredImageDescriptorError, even when the image is already
//     pinned in-line. This is the fail-loud guard: a malformed digest (typo,
//     truncation, or a user-supplied value override that lands in the CRD)
//     must not silently propagate into the BOM, PURL, or SBOM output.
//   - Image already carries an `@`-digest → returned unchanged (the
//     in-line digest wins; we do not silently overwrite).
//   - Otherwise the digest is appended as `image@digest`, preserving any
//     tag already present (e.g., `repo:0.1.2@sha256:abc…`).
func appendCRDDigest(image, field, digest string, node *yaml.Node) (string, error) {
	if digest == "" || strings.Contains(digest, helmTemplatePlaceholder) {
		return image, nil
	}
	if !digestform.IsAccepted(digest) {
		return "", invalidDescriptorMember(field, node,
			fmt.Sprintf("must be a digest such as sha256:<64 lowercase hex chars>, got %q", digest))
	}
	if strings.Contains(image, "@") {
		return image, nil
	}
	return image + "@" + digest, nil
}

// invalidDescriptorMember reports a malformed image field at node's position
// as an invalidStructuredImageDescriptorError.
func invalidDescriptorMember(field string, node *yaml.Node, reason string) error {
	return errors.Wrap(
		errors.ErrCodeInvalidRequest,
		"invalid image descriptor member",
		&invalidStructuredImageDescriptorError{
			field:  field,
			line:   node.Line,
			column: node.Column,
			reason: reason,
		},
	)
}

func isLikelyImage(v string) bool {
	if v == "" || v == "null" || strings.EqualFold(v, "true") || strings.EqualFold(v, "false") {
		return false
	}
	if strings.Contains(v, "{{") || strings.Contains(v, "}}") {
		return false
	}
	if strings.Contains(v, helmTemplatePlaceholder) {
		return false
	}
	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "./") {
		return false
	}
	// A real container image reference carries at least one of:
	//   - a registry host as the first path segment (contains "." or ":"
	//     or equals "localhost"),
	//   - a ":tag" after the last "/",
	//   - an "@<digest>" suffix.
	// Bare scalars like "vgpu-manager" or "driver" that the extractor
	// sometimes lifts from disabled CRD-style placeholders (chart-default
	// sub-images whose enclosing section sets `enabled: false`) don't
	// represent real deployments and dilute the published BOM. Reject
	// them here rather than chase per-chart enable flags.
	if !hasTagOrDigest(v) && !hasRegistryFirstSegment(v) {
		return false
	}
	return true
}

// hasTagOrDigest reports whether v carries a `:tag` after its last `/`
// or an `@digest` suffix.
func hasTagOrDigest(v string) bool {
	if strings.Contains(v, "@") {
		return true
	}
	lastSlash := strings.LastIndex(v, "/")
	lastColon := strings.LastIndex(v, ":")
	return lastColon > lastSlash
}

// hasRegistryFirstSegment reports whether v's first path segment looks
// like a registry host (contains "." or ":" or equals "localhost").
func hasRegistryFirstSegment(v string) bool {
	first, _, _ := strings.Cut(v, "/")
	return isRegistryHost(first)
}

// passedImage is an image a container passes to its process, with the field it
// is found in and the name or index of its element there. The name is the env
// entry's name or the flag before the "=" of an args or command element.
// repeat counts the earlier elements of the field with the same name, apart
// from env entries a later entry always replaces before anything reads them,
// and repeated reports that the field has more than one such element.
type passedImage struct {
	image, field, name string
	index, repeat      int
	repeated           bool
}

// leaf returns the site leaf of p, such as args[2], args[--helper-image],
// env[HELPER_IMAGE], or env[HELPER]#2 for the second entry named HELPER.
func (p passedImage) leaf() string {
	leaf := p.field + elementKey(p.name, p.index)
	if p.repeat > 0 {
		leaf += "#" + strconv.Itoa(p.repeat+1)
	}
	return leaf
}

// containerValueImages returns the image references that mapping n passes
// to its process as an args or command element, the part after the first "="
// in such an element that starts with "-", or an env entry's value, when n
// also has an image scalar, set directly or through a YAML merge key. Each
// value must pass isPassedImage. For a mapping x has already scanned, it
// returns what it found then when x keeps sites, and otherwise nil. It returns
// the budget's error once reading n's merge targets, decoding a shared
// sequence, reading an env entry's merges, or counting the references of a
// reused env value takes x past its budget.
func containerValueImages(n *yaml.Node, x *extraction) ([]passedImage, error) {
	if found, ok := x.scanned[n]; ok {
		if x.sites != nil {
			return found, nil
		}
		return nil, nil
	}
	x.scanned[n] = nil
	f := containerFieldsOf(n, x.containers, x.budget)
	if err := x.budget.check(); err != nil {
		return nil, err
	}
	if f.image == nil || (f.args == nil && f.command == nil && f.env == nil) {
		return nil, nil
	}
	// Decoding a whole wide mapping, such as a ConfigMap's data, takes time
	// quadratic in its key count, so only the four resolved values are decoded.
	if scalarValue(f.image) == "" {
		return nil, nil
	}
	reused := map[*yaml.Node]bool{}
	for _, seq := range []*yaml.Node{f.args, f.command, f.env} {
		again, err := x.chargeDecode(seq)
		if err != nil {
			return nil, err
		}
		reused[seq] = again
	}
	var out []passedImage
	for _, field := range []struct {
		name string
		seq  *yaml.Node
	}{{keyArgs, f.args}, {keyCommand, f.command}} {
		elements, err := x.passedElements(field.seq, yaml.ScalarNode)
		if err != nil {
			return nil, err
		}
		flags, total := map[nameID]int{}, map[nameID]int{}
		for _, e := range elements {
			total[e.name]++
		}
		for _, e := range elements {
			repeat := 0
			if e.name != noName {
				// A bare flag is skipped. The element after it is checked on
				// its own.
				repeat = flags[e.name]
				flags[e.name]++
				if !e.hasValue {
					continue
				}
			}
			if e.image {
				out = append(out, passedImage{image: e.value, field: field.name, name: e.nameText, index: e.index,
					repeat: repeat, repeated: e.name != noName && total[e.name] > 1})
			}
		}
	}
	env, err := x.passedElements(f.env, yaml.MappingNode)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(env, func(e indexedElement) bool { return e.image }) {
		env = nil
	}
	if err := x.chargeReads(env, reused[f.env]); err != nil {
		return nil, err
	}
	names, total := map[nameID]int{}, map[nameID]int{}
	shadowed := envShadowed(env)
	for j, e := range env {
		if !shadowed[j] {
			total[e.name]++
		}
	}
	for j, e := range env {
		if shadowed[j] {
			continue
		}
		repeat := 0
		if e.name != noName {
			repeat = names[e.name]
			names[e.name]++
		}
		if e.image {
			out = append(out, passedImage{image: e.value, field: keyEnv, name: e.nameText, index: e.index,
				repeat: repeat, repeated: e.name != noName && total[e.name] > 1})
		}
	}
	if x.sites != nil {
		x.scanned[n] = out
	}
	return out, nil
}

// chargeDecode charges each element of sequence n as an alias visit when
// another container has already decoded n, before n is decoded again, and
// reports whether one had. Many containers can share one sequence through
// aliases or merge keys, so decoding it for each would otherwise expand a
// render past its size.
func (x *extraction) chargeDecode(n *yaml.Node) (bool, error) {
	if x.decoded == nil || n == nil {
		return false, nil
	}
	if n = dealias(n); n.Kind != yaml.SequenceNode {
		return false, nil
	}
	if !x.decoded[n] {
		x.decoded[n] = true
		return false, nil
	}
	return true, x.budget.charge(int64(len(n.Content)))
}

// chargeReads charges, as alias visits, the $(name) references of each env
// entry reached through an alias or reusing a value another entry read, or of
// every entry when another container already read env, before envShadowed
// reads them again.
func (x *extraction) chargeReads(env []indexedElement, reused bool) error {
	var n int64
	for _, e := range env {
		if reused || e.aliased || e.sharedValue {
			n += int64(len(e.reads()))
		}
	}
	return x.budget.charge(n)
}

// passedElement is what containerValueImages reads from one args, command or
// env element, worked out once per element node. name is the interned flag
// before the "=" of an args or command element that starts with "-", or the
// env entry's name, and noName for an element with neither. An env value's
// image check and references are worked out once per value node, and
// sharedValue reports an entry that reuses a value another entry read.
type passedElement struct {
	name        nameID
	nameText    string
	value       string
	hasValue    bool
	image       bool
	valueFrom   bool
	refs        *envRefs
	sharedValue bool
}

// envRefs holds the $(name) references of one env value node. They are found
// only when the env list is checked for shadowing, which a list holding no
// image skips.
type envRefs struct {
	names []nameID
	found bool
}

// reads returns the names env entry e's value references, found once per
// value node, however many entries share it.
func (e *passedElement) reads() []nameID {
	r := e.refs
	if !r.found {
		r.found = true
		envReferences(e.value, func(name string) { r.names = append(r.names, internName(name)) })
	}
	return r.names
}

// indexedElement is a passedElement at its index in its list, and whether
// the list reaches it through an alias.
type indexedElement struct {
	*passedElement
	index   int
	aliased bool
}

// passedElements returns the elements of sequence n of the given kind with
// their indexes in n. An element of another kind, such as a mapping in a list
// of strings or a null in a list of env entries, is skipped, and the elements
// after it keep their own indexes. An element is kept even when one of its
// members does not decode, so an env entry with a malformed name still yields
// its value. A nil n or one that is not a sequence has none. It returns the
// budget's error once reading an env entry's merges takes x past its budget.
func (x *extraction) passedElements(n *yaml.Node, kind yaml.Kind) ([]indexedElement, error) {
	if n == nil {
		return nil, nil
	}
	if n = dealias(n); n.Kind != yaml.SequenceNode {
		return nil, nil
	}
	elements := make([]indexedElement, 0, len(n.Content))
	for i, c := range n.Content {
		aliased := c.Kind == yaml.AliasNode
		if c = dealias(c); c.Kind != kind {
			continue
		}
		e, ok, err := x.passedElement(c)
		if err != nil {
			return nil, err
		}
		if ok {
			elements = append(elements, indexedElement{e, i, aliased})
		}
	}
	return elements, nil
}

// passedElement returns what scalar or env mapping c holds, and false when it
// does not decode, reading c once however many aliases reach it.
func (x *extraction) passedElement(c *yaml.Node) (*passedElement, bool, error) {
	if e, ok := x.elements[c]; ok {
		return e, e != nil, nil
	}
	var e passedElement
	var typeErr *yaml.TypeError
	if c.Kind == yaml.ScalarNode {
		var v string
		if err := c.Decode(&v); err != nil && !stderrors.As(err, &typeErr) {
			x.elements[c] = nil
			return nil, false, nil
		}
		e.value, e.hasValue = v, true
		if strings.HasPrefix(v, "-") {
			e.nameText, e.value, e.hasValue = strings.Cut(v, "=")
			e.name = internName(e.nameText)
		}
	} else {
		effective, err := x.effectiveMapping(c)
		if err != nil {
			return nil, false, err
		}
		name, value := lastValue(effective, "name"), lastValue(effective, "value")
		e.hasValue = true
		// A null valueFrom decodes as absent, so the entry has no source.
		valueFrom := lastValue(effective, "valueFrom")
		e.valueFrom = valueFrom != nil && (valueFrom.Kind != yaml.ScalarNode || valueFrom.ShortTag() != yamlNullTag)
		// A name or value node is decoded once, however many entries reach it,
		// since a !!binary node decodes to new text each time.
		id, ok := x.nameIDs[name]
		if !ok || name == nil {
			id = internName(decodedScalar(name))
			if name != nil {
				x.nameIDs[name] = id
			}
		}
		e.name = id
		if id != noName {
			e.nameText = id.Value()
		}
		if read, ok := x.values[value]; ok && value != nil {
			e.value, e.refs, e.image, e.sharedValue = read.value, read.refs, read.image, true
			x.elements[c] = &e
			return &e, true, nil
		}
		e.value, e.refs = decodedScalar(value), &envRefs{}
		e.image = isPassedImage(e.value)
		if value != nil {
			x.values[value] = &e
		}
		x.elements[c] = &e
		return &e, true, nil
	}
	e.image = e.hasValue && isPassedImage(e.value)
	x.elements[c] = &e
	return &e, true, nil
}

// nameID is an interned flag or env name, compared without reading the name
// again.
type nameID = unique.Handle[string]

// noName is the nameID of an element without a name.
var noName nameID

// internName returns the nameID of name, or noName when name is empty.
func internName(name string) nameID {
	if name == "" {
		return noName
	}
	return unique.Make(name)
}

// decodedScalar returns n decoded as a string, as Kubernetes reads it, so a
// !!binary value is its decoded text. It returns "" when n is nil, null, not
// a scalar, or does not decode as a string.
func decodedScalar(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	// yaml.v3 compares every pair of a mapping's keys before it rejects the
	// mapping as a string, so only a scalar is decoded.
	var s string
	if n = dealias(n); n.Kind != yaml.ScalarNode || n.Decode(&s) != nil {
		return ""
	}
	return s
}

// lastValue returns the value node of the last key of mapping n written key,
// with its aliases followed, as Kubernetes reads a repeated key, or nil.
func lastValue(n *yaml.Node, key string) *yaml.Node {
	var v *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		if dealias(n.Content[i]).Value == key {
			v = dealias(n.Content[i+1])
		}
	}
	return v
}

// scalarValue returns the text of scalar n with its alias followed, or "" for
// a nil n, a null, or a node that is not a scalar.
func scalarValue(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	if n = dealias(n); n.Kind != yaml.ScalarNode || n.ShortTag() == yamlNullTag {
		return ""
	}
	return n.Value
}

// envShadowed reports, for each entry of env, whether a later entry always
// replaces its value before anything can read it. That takes a later literal
// value for the same name, with no entry from the next one through that one
// reading $(name) as kubelet expands it, where $$ is an escaped $. A later
// valueFrom does not shadow, since one that resolves to nothing leaves the
// earlier value in place. A null valueFrom is no source, so its entry sets a
// literal value, empty when it has none. An entry without a name neither
// shadows nor is shadowed.
func envShadowed(env []indexedElement) []bool {
	shadowed := make([]bool, len(env))
	// replaced holds, for each name, whether the entries after the current
	// one replace it before they read it.
	replaced := map[nameID]bool{}
	for i := len(env) - 1; i >= 0; i-- {
		e := env[i]
		if e.name != noName {
			shadowed[i] = replaced[e.name]
			if !e.valueFrom {
				replaced[e.name] = true
			}
		}
		for _, name := range e.reads() {
			replaced[name] = false
		}
	}
	return shadowed
}

// envReferences calls read with the name of each $(name) reference in v, as
// kubelet's expansion finds them, where $$ is an escaped $. It reads v once.
// A $( with no ) after it ends the scan, since no later $( can close either.
func envReferences(v string, read func(string)) {
	for i := 0; i+1 < len(v); i++ {
		if v[i] != '$' {
			continue
		}
		switch v[i+1] {
		case '$':
			i++
		case '(':
			end := strings.IndexByte(v[i+2:], ')')
			if end < 0 {
				return
			}
			read(v[i+2 : i+2+end])
			i += 2 + end
		}
	}
}

// embeddedDocument holds the sites and lists extractImages returned for YAML
// embedded in a scalar. Its images and drivers are added when it is read.
type embeddedDocument struct {
	sites map[string]string
	lists map[string][]string
}

// containerFields holds the value nodes of the members containerValueImages
// reads. Each is nil when the mapping does not set it.
type containerFields struct {
	image, args, command, env *yaml.Node
}

// containerFieldsOf returns the image, args, command and env value nodes of
// mapping n after its merge keys apply as Kubernetes applies them. Each merge
// key applies in place, so a later key overrides an earlier one, and in a list
// of merge targets an earlier one overrides a later one. memo holds each
// mapping already resolved, so a target merged many times is resolved once,
// and maps a mapping still being resolved to nil, so an alias cycle ends.
func containerFieldsOf(n *yaml.Node, memo map[*yaml.Node]*containerFields, budget *siteBudget) containerFields {
	n = dealias(n)
	if n.Kind != yaml.MappingNode {
		return containerFields{}
	}
	if f, ok := memo[n]; ok {
		if f == nil {
			return containerFields{}
		}
		return *f
	}
	memo[n] = nil
	var f containerFields
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if isMergeKey(k) {
			targets := mergeTargets(v)
			for j := len(targets) - 1; j >= 0; j-- {
				// A lookup past the budget stops, and the caller returns the
				// budget's error.
				if budget.add(1) {
					break
				}
				m := containerFieldsOf(targets[j], memo, budget)
				f.image = cmp.Or(m.image, f.image)
				f.args = cmp.Or(m.args, f.args)
				f.command = cmp.Or(m.command, f.command)
				f.env = cmp.Or(m.env, f.env)
			}
			continue
		}
		switch dealias(k).Value {
		case imageKey:
			f.image = v
		case keyArgs:
			f.args = v
		case keyCommand:
			f.command = v
		case keyEnv:
			f.env = v
		}
	}
	memo[n] = &f
	return f
}

// isPassedImage reports whether v, a value a container passes to its
// process, is a pullable image reference. It is stricter than isLikelyImage
// because such values are mostly not images. v must parse as a reference on
// its own, which rules out whitespace, URLs and paths. Its first path segment
// must be a registry host that contains a "." or is "localhost", with an
// optional port, and it must carry a tag or a digest. A tag that is a
// Kubernetes taint effect is rejected. Its digest is checked by reference
// parsing, which accepts sha384 as well as what digestform.IsAccepted accepts.
//
// An extended resource and quantity such as example.com/foo:1 cannot be told
// apart from an image and is accepted.
func isPassedImage(v string) bool {
	if strings.Contains(v, helmTemplatePlaceholder) {
		return false
	}
	ref, err := reference.Parse(v)
	if err != nil {
		return false
	}
	named, ok := ref.(reference.Named)
	if !ok {
		return false
	}
	if host, _, _ := strings.Cut(reference.Domain(named), ":"); host != "localhost" && !strings.Contains(host, ".") {
		return false
	}
	if tagged, ok := ref.(reference.Tagged); ok {
		switch corev1.TaintEffect(strings.TrimSuffix(tagged.Tag(), "-")) {
		case corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
			// A taint written key:effect, such as nvidia.com/gpu:NoSchedule,
			// or key:effect- to remove it, parses as a tagged reference.
			return false
		}
		return true
	}
	_, digested := ref.(reference.Digested)
	return digested
}

// ImageRef is a parsed container image reference.
type ImageRef struct {
	Raw        string // original string
	Registry   string // host[:port], e.g., "nvcr.io" or "docker.io"
	Repository string // path after registry, e.g., "nvidia/gpu-operator"
	Tag        string // ":tag" portion if present
	Digest     string // "@sha256:..." portion if present
}

// ParseImageRef splits a container image reference into its parts using the
// standard Docker rules: a leading segment is treated as the registry when it
// contains a "." or ":" or equals "localhost"; otherwise the registry defaults
// to "docker.io".
func ParseImageRef(s string) ImageRef {
	ref := ImageRef{Raw: s}
	rest := s

	if i := strings.Index(rest, "@"); i >= 0 {
		ref.Digest = rest[i+1:]
		rest = rest[:i]
	}

	if first, tail, ok := strings.Cut(rest, "/"); ok && isRegistryHost(first) {
		ref.Registry = first
		rest = tail
	} else {
		ref.Registry = "docker.io"
	}

	if i := strings.LastIndex(rest, ":"); i >= 0 && !strings.Contains(rest[i+1:], "/") {
		ref.Tag = rest[i+1:]
		rest = rest[:i]
	}
	// Docker Hub canonicalization: a single-segment name like "nginx" or
	// "busybox" lives under the implicit "library/" namespace. Normalizing
	// here means `nginx` and `docker.io/library/nginx` produce the same
	// PURL and de-dupe correctly in the BOM.
	if ref.Registry == "docker.io" && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	ref.Repository = rest
	return ref
}

func isRegistryHost(s string) bool {
	if s == "localhost" {
		return true
	}
	return strings.ContainsAny(s, ".:")
}

// PURL returns the Package URL for the image reference using the OCI type.
//
// Per the purl-spec OCI definition
// (https://github.com/package-url/purl-spec/blob/main/types-doc/oci-definition.md),
// the canonical form is:
//
//	pkg:oci/<name>@<digest>?repository_url=<registry>/<namespace>/<name>&tag=<tag>
//
// where <name> is the last path segment of the image repository, the
// repository_url is the FULL artifact path (including the name), and the
// digest is the canonical version. Tags are mutable and live in qualifiers.
//
// When a digest is not available (the common case for our reference BOM
// today, since most chart defaults pin only by tag), this function falls back
// to using the tag in the @<version> position. That deviates from strict
// spec conformance but preserves the version information consumers need.
// As soon as we adopt digest pinning end-to-end, the output becomes
// fully spec-conformant with no callsite changes.
func (r ImageRef) PURL() string {
	name := r.Repository
	namespace := ""
	if i := strings.LastIndex(r.Repository, "/"); i >= 0 {
		namespace = r.Repository[:i]
		name = r.Repository[i+1:]
	}

	repoURL := r.Registry
	if namespace != "" {
		repoURL += "/" + namespace
	}
	repoURL += "/" + name

	var version string
	switch {
	case r.Digest != "":
		version = r.Digest
	case r.Tag != "":
		version = r.Tag
	}

	out := "pkg:oci/" + name
	if version != "" {
		out += "@" + version
	}
	out += "?repository_url=" + repoURL
	if r.Digest != "" && r.Tag != "" {
		out += "&tag=" + r.Tag
	}
	return out
}
