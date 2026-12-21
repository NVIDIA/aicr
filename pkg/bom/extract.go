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
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"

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

// Container fields whose values pass images to the process.
const (
	keyArgs    = "args"
	keyCommand = "command"
	keyEnv     = "env"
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
	x, err := walkYAML(data, false)
	if err != nil {
		return ImageSet{}, err
	}
	set := ImageSet{Images: make([]string, 0, len(x.seen)), Drivers: x.drivers}
	for img := range x.seen {
		set.Images = append(set.Images, img)
	}
	sort.Strings(set.Images)
	slices.SortStableFunc(set.Drivers, func(a, b DriverImage) int { return strings.Compare(a.Ref, b.Ref) })
	return set, nil
}

// ExtractImageSitesFromYAML returns the images ExtractImageSetFromYAML lists
// apart from driver descriptors, keyed by the site each is found at, so two
// renders of one chart can be compared value by value. A site is the object's
// apiVersion, kind, namespace and name, or "document" when it has none, then
// ":" and the path of keys to the value. A list element is named by its name
// field, or by its index when it has none. An image a container passes to its
// process is named by its flag, as args[--flag], by its env name, as
// env[NAME], or by its index in args, command or env. YAML embedded in a
// scalar is named by the scalar's site, "|", and its own site. Images found at
// one site get a count from the second, such as #2, in the order they appear.
//
// It returns an ErrCodeInvalidRequest error for YAML with an alias or a merge
// key, where a value can take effect at more than one site or at a site other
// than the one it is written at. YAML embedded in a scalar is read for sites,
// and refused, only when it holds an image other than a driver descriptor. It
// also returns the errors ExtractImageSetFromYAML returns.
func ExtractImageSitesFromYAML(data []byte) (map[string]string, error) {
	sites, _, err := ExtractImageSitesWithListsFromYAML(data)
	return sites, err
}

// ExtractImageSitesWithListsFromYAML returns in sites what
// ExtractImageSitesFromYAML returns, and in lists, for each site placed by
// position, the lists that place it, outermost first. A list element named by
// its index, an args or command element without a flag, and an env entry
// without a name are placed by position in their list. Images found at one
// site are placed by position in that site, since only their order tells them
// apart.
func ExtractImageSitesWithListsFromYAML(data []byte) (sites map[string]string, lists map[string][]string, err error) {
	x, err := walkYAML(data, true)
	if err != nil {
		return nil, nil, err
	}
	sites, lists = map[string]string{}, map[string][]string{}
	count, seen := map[string]int{}, map[string]int{}
	for _, f := range x.found {
		count[f.site]++
	}
	for _, f := range x.found {
		key, placed := f.site, f.lists
		if count[f.site] > 1 {
			// Every site ends in an image key or "]", so no count takes the
			// site of another image.
			seen[f.site]++
			if seen[f.site] > 1 {
				key += "#" + strconv.Itoa(seen[f.site])
			}
			placed = append(slices.Clip(placed), f.site)
		}
		sites[key] = f.image
		if len(placed) > 0 {
			lists[key] = placed
		}
	}
	return sites, lists, nil
}

// walkYAML walks each document of data, keeping the site of each image when
// withSites is set.
func walkYAML(data []byte, withSites bool) (*extraction, error) {
	x := &extraction{
		seen:       map[string]struct{}{},
		containers: map[*yaml.Node]*containerFields{},
		scanned:    map[*yaml.Node]bool{},
		withSites:  withSites,
	}
	err := EachYAMLDocument(stripHelmTemplates(data), func(node *yaml.Node) error {
		x.kind = documentKind(node)
		x.driverOff = x.kind == kindClusterPolicy && clusterPolicyDriverOff(node)
		if withSites {
			x.path = []pathSegment{{key: objectIdentity(node)}}
		}
		return walkForImages(node, "", x)
	})
	if err != nil {
		return nil, err
	}
	return x, nil
}

// objectIdentity returns the apiVersion, kind, and namespace/name of a
// document's root object, each that it sets, or "document" when it sets none.
func objectIdentity(doc *yaml.Node) string {
	var root *yaml.Node
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		root = doc.Content[0]
	}
	metadata := mappingValue(root, "metadata")
	name := mappingScalar(metadata, "name")
	if namespace := mappingScalar(metadata, "namespace"); namespace != "" {
		name = namespace + "/" + name
	}
	fields := slices.DeleteFunc([]string{mappingScalar(root, "apiVersion"), mappingScalar(root, "kind"), name},
		func(s string) bool { return s == "" })
	if len(fields) == 0 {
		return "document"
	}
	return strings.Join(fields, " ")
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

// extraction accumulates the results of one walk. kind is the `kind` of the
// document being walked and driverOff reports that it is a ClusterPolicy with
// spec.driver.enabled=false. containers caches containerFieldsOf for every
// mapping resolved so far, and scanned holds the mappings containerValueImages
// has already read, since the walk reaches a mapping again through each alias.
// When withSites is set, path holds the document's identity and the keys from
// it to the node being walked, and found holds each image with its site.
type extraction struct {
	seen       map[string]struct{}
	drivers    []DriverImage
	kind       string
	driverOff  bool
	containers map[*yaml.Node]*containerFields
	scanned    map[*yaml.Node]bool
	withSites  bool
	path       []pathSegment
	found      []siteImage
}

// pathSegment is one key of the path of the node being walked. index reports
// whether it names a list element by its index.
type pathSegment struct {
	key   string
	index bool
}

// siteImage is an image found at site, and the lists that place it by
// position, outermost first.
type siteImage struct {
	site, image string
	lists       []string
}

func (x *extraction) addDriver(d DriverImage) {
	if !slices.Contains(x.drivers, d) {
		x.drivers = append(x.drivers, d)
	}
}

// add records img, found at leaf below the node being walked. A positional
// leaf is placed by position in the list named by the site of field.
func (x *extraction) add(img, leaf, field string, positional bool) {
	x.seen[img] = struct{}{}
	if !x.withSites {
		return
	}
	lists := x.indexLists()
	if positional {
		lists = append(lists, x.site(field))
	}
	x.found = append(x.found, siteImage{site: x.site(leaf), image: img, lists: lists})
}

// site returns the site of leaf below the node being walked, or of that node
// when leaf is empty. A list element joins the path without a dot.
func (x *extraction) site(leaf string) string {
	return siteOf(x.path, leaf)
}

// siteOf returns the site of leaf below path.
func siteOf(path []pathSegment, leaf string) string {
	var b strings.Builder
	b.WriteString(path[0].key)
	b.WriteString(":")
	join := func(key string, first bool) {
		if !first && !strings.HasPrefix(key, "[") {
			b.WriteString(".")
		}
		b.WriteString(key)
	}
	for i, p := range path[1:] {
		join(p.key, i == 0)
	}
	if leaf != "" {
		join(leaf, len(path) == 1)
	}
	return b.String()
}

// indexLists returns the site of each list on the path of the node being
// walked that names its element by index, outermost first.
func (x *extraction) indexLists() []string {
	var lists []string
	for i, p := range x.path {
		if p.index {
			lists = append(lists, siteOf(x.path[:i], ""))
		}
	}
	return lists
}

// push adds key to the path of the node being walked when sites are kept, and
// returns the function that removes it.
func (x *extraction) push(key string, index bool) func() {
	if !x.withSites {
		return func() {}
	}
	x.path = append(x.path, pathSegment{key: key, index: index})
	return func() { x.path = x.path[:len(x.path)-1] }
}

// refuseShared returns the error for node n, which places one node at several
// sites.
func refuseShared(n *yaml.Node) error {
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("line %d: image sites are not read from YAML with "+
		"an alias or a merge key, since it places one value at more than one site", n.Line))
}

// documentKind returns the `kind` scalar of a document's root mapping, or "".
func documentKind(doc *yaml.Node) string {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return ""
	}
	return mappingScalar(doc.Content[0], "kind")
}

// mappingValue returns the value node of key in mapping n, following an
// alias, or nil.
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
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

// dealias returns the node alias n refers to, or n when it is not an alias.
func dealias(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return n.Alias
	}
	return n
}

// mappingScalar returns the trimmed scalar value of key in mapping n, or "".
func mappingScalar(n *yaml.Node, key string) string {
	if v := mappingValue(n, key); v != nil && v.Kind == yaml.ScalarNode {
		return strings.TrimSpace(v.Value)
	}
	return ""
}

// clusterPolicyDriverOff reports whether the ClusterPolicy document doc sets
// spec.driver.enabled to false.
func clusterPolicyDriverOff(doc *yaml.Node) bool {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return false
	}
	driver := mappingValue(mappingValue(doc.Content[0], keySpec), keyDriver)
	return driver != nil && strings.EqualFold(mappingScalar(driver, keyEnabled), "false")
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
	switch n.Kind {
	case yaml.MappingNode:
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
			imgMappings                                 []*yaml.Node
			imgMappingKeys                              []string
		)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if x.withSites && (k.Kind == yaml.AliasNode || k.ShortTag() == yamlMergeTag) {
				return refuseShared(k)
			}
			target := dealias(v)
			if isStructuredImageKey(k.Value) && target.Kind == yaml.MappingNode {
				imgMappings = append(imgMappings, target)
				imgMappingKeys = append(imgMappingKeys, k.Value)
				continue
			}
			if target.Kind != yaml.ScalarNode {
				continue
			}
			switch k.Value {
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
		for i, imgMapping := range imgMappings {
			mapped, err := imageReferenceFromMapping(imgMapping)
			if err != nil {
				return err
			}
			if isLikelyImage(mapped) {
				x.add(mapped, imgMappingKeys[i], "", false)
			}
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
					x.addDriver(newDriverImage(driverKind, site, withDigest, n, x.driverOff))
				} else {
					x.add(withDigest, imageKey, "", false)
				}
			}
		}
		for _, p := range containerValueImages(n, x) {
			x.add(p.image, p.leaf, p.field, p.positional)
		}

		// Second pass: recurse into every value to catch image references
		// nested deeper in the document.
		for i := 0; i+1 < len(n.Content); i += 2 {
			key := n.Content[i].Value
			pop := x.push(key, false)
			err := walkForImages(n.Content[i+1], key, x)
			pop()
			if err != nil {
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
		if x.withSites {
			return refuseShared(n)
		}
		// Follow the anchor target so an `image:` value reached via *alias
		// is still surveyed. Rare in K8s manifests but cheap to handle.
		return walkForImages(n.Alias, parentKey, x)
	case yaml.ScalarNode:
		return walkEmbeddedYAMLScalar(n, x)
	}
	return nil
}

// walkSequence walks each element of list n, naming it in the path by its
// name field, or by its index when it has none.
func walkSequence(n *yaml.Node, parentKey string, x *extraction) error {
	for i, c := range n.Content {
		pop := func() {}
		if x.withSites {
			name := ""
			if c.Kind == yaml.MappingNode {
				name = mappingScalar(c, "name")
			}
			pop = x.push(elementKey(name, i), name == "")
		}
		err := walkForImages(c, parentKey, x)
		pop()
		if err != nil {
			return err
		}
	}
	return nil
}

// walkEmbeddedYAMLScalar recurses into n if its value is itself a
// serialized YAML document, merging any images and drivers found into x. It
// returns nil, not an error, when n's value isn't valid YAML (a script, a
// certificate). An invalid image descriptor inside a real embedded document
// still returns an error, as does, when x keeps sites, an embedded document
// that holds an image and whose sites cannot be read. The embedded document is
// walked with its own kind.
func walkEmbeddedYAMLScalar(n *yaml.Node, x *extraction) error {
	if !strings.Contains(n.Value, "\n") {
		return nil
	}
	set, err := ExtractImageSetFromYAML([]byte(n.Value))
	if err != nil {
		if IsInvalidStructuredImageDescriptor(err) {
			return err
		}
		return nil
	}
	for _, img := range set.Images {
		x.seen[img] = struct{}{}
	}
	for _, d := range set.Drivers {
		x.addDriver(d)
	}
	if !x.withSites || len(set.Images) == 0 {
		return nil
	}
	inner, err := walkYAML([]byte(n.Value), true)
	if err != nil {
		return err
	}
	prefix, outer := x.site("")+"|", x.indexLists()
	for _, f := range inner.found {
		lists := slices.Clone(outer)
		for _, l := range f.lists {
			lists = append(lists, prefix+l)
		}
		x.found = append(x.found, siteImage{site: prefix + f.site, image: f.image, lists: lists})
	}
	return nil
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

// passedImage is an image a container passes to its process, with its site
// leaf below the container, such as args[--image] or env[HELPER], and the
// field it is in. positional reports whether it is named by its index, as an
// args or command element without a flag or an env entry without a name.
type passedImage struct {
	image, leaf, field string
	positional         bool
}

// containerValueImages returns the images that mapping n passes to its
// process as an args or command element, the part after the first "=" in such
// an element that starts with "-", or an env entry's value, when n also has an
// image scalar, set directly or through a YAML merge key. Each value must pass
// isPassedImage. It returns nil for a mapping x has already scanned.
func containerValueImages(n *yaml.Node, x *extraction) []passedImage {
	if x.scanned[n] {
		return nil
	}
	x.scanned[n] = true
	f := containerFieldsOf(n, x.containers)
	if f.image == nil || (f.args == nil && f.command == nil && f.env == nil) {
		return nil
	}
	// Decoding a whole wide mapping, such as a ConfigMap's data, takes time
	// quadratic in its key count, so only the four resolved values are decoded.
	var image string
	if f.image.Decode(&image) != nil || image == "" {
		return nil
	}
	var out []passedImage
	for _, field := range []struct {
		name string
		node *yaml.Node
	}{{keyArgs, f.args}, {keyCommand, f.command}} {
		if field.node == nil || dealias(field.node).Kind != yaml.SequenceNode {
			continue
		}
		for i, c := range dealias(field.node).Content {
			// An element that does not decode as a string, such as a mapping,
			// is skipped, and the elements after it keep their own indexes.
			var v string
			if c.Decode(&v) != nil {
				continue
			}
			leaf, positional := field.name+elementKey("", i), true
			if strings.HasPrefix(v, "-") {
				// A bare flag is skipped. The element after it is checked on its own.
				flag, flagValue, ok := strings.Cut(v, "=")
				if !ok {
					continue
				}
				v, leaf, positional = flagValue, field.name+"["+flag+"]", false
			}
			if isPassedImage(v) {
				out = append(out, passedImage{image: v, leaf: leaf, field: field.name, positional: positional})
			}
		}
	}
	var env []envEntry
	if f.env != nil {
		// A type error, such as a non-mapping env element, leaves env holding
		// every entry that did decode.
		_ = f.env.Decode(&env)
	}
	for i, e := range env {
		if isPassedImage(e.Value) && !envShadowed(env, i) {
			out = append(out, passedImage{image: e.Value, leaf: keyEnv + elementKey(e.Name, i), field: keyEnv,
				positional: e.Name == ""})
		}
	}
	return out
}

// elementKey returns the path key of a list element named name at index i,
// [name], or [i] when name is empty.
func elementKey(name string, i int) string {
	if name == "" {
		return "[" + strconv.Itoa(i) + "]"
	}
	return "[" + name + "]"
}

// envEntry is the part of a container env entry containerValueImages reads.
type envEntry struct {
	Name, Value string
	ValueFrom   *yaml.Node `yaml:"valueFrom"`
}

// envShadowed reports whether a later entry of env always replaces the value
// of env[i] before anything can read it. That takes a later literal value for
// the same name, with no entry from env[i+1] through that one reading
// $(name) as kubelet expands it, where $$ is an escaped $. A later valueFrom
// does not shadow, since one that resolves to nothing leaves the earlier value
// in place.
func envShadowed(env []envEntry, i int) bool {
	read := false
	readsName := func(name string) string {
		read = read || name == env[i].Name
		return ""
	}
	for _, e := range env[i+1:] {
		expansion.Expand(e.Value, readsName)
		if read {
			return false
		}
		if e.Name == env[i].Name && e.ValueFrom == nil {
			return true
		}
	}
	return false
}

// containerFields holds the value nodes of the members containerValueImages
// reads. Each is nil when the mapping does not set it.
type containerFields struct {
	image, args, command, env *yaml.Node
}

// containerFieldsOf returns the image, args, command and env value nodes of
// mapping n after its merge keys apply. A key in n wins over a merged one, and
// an earlier merge target wins over a later one. memo holds each mapping
// already resolved, so a target merged many times is resolved once, and maps a
// mapping still being resolved to nil, so an alias cycle ends.
func containerFieldsOf(n *yaml.Node, memo map[*yaml.Node]*containerFields) containerFields {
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
	var merged []containerFields
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := dealias(n.Content[i]), n.Content[i+1]
		// A quoted "<<" is a string key, so the resolved tag decides a merge.
		if k.ShortTag() == yamlMergeTag {
			targets := []*yaml.Node{v}
			if t := dealias(v); t.Kind == yaml.SequenceNode {
				targets = t.Content
			}
			for _, t := range targets {
				merged = append(merged, containerFieldsOf(t, memo))
			}
			continue
		}
		switch k.Value {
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
	for _, m := range merged {
		f.image = cmp.Or(f.image, m.image)
		f.args = cmp.Or(f.args, m.args)
		f.command = cmp.Or(f.command, m.command)
		f.env = cmp.Or(f.env, m.env)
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
