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

package assess

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
)

// Kind and APIVersion identify an Assessment document: the ADR-022 §7
// default for a new kind. ReadAssessment reads it back through
// header.IsSupportedImageAssessment.
const (
	Kind       = "ImageAssessment"
	APIVersion = header.GroupVersionV1Beta1
)

// Where an image's digest came from: its reference, a registry lookup at
// ResolvedAt, a scan result, as the registry served it when scanned, or a
// registry lookup the earlier assessment given to WithDigestsFrom made at
// PriorResolvedAt.
const (
	DigestSourceReference  = "reference"
	DigestSourceRegistry   = "registry"
	DigestSourceScan       = "scan"
	DigestSourceAssessment = "assessment"
)

// Where the required platforms came from.
const (
	PlatformSourceRecipe   = "recipe"
	PlatformSourceOverride = "override"
)

// systemPlatform is the platform assumed for system nodes, which a recipe
// does not name.
const systemPlatform = "linux/amd64"

// pullPolicyNever is the imagePullPolicy under which the kubelet runs only an
// image the node already holds.
const pullPolicyNever = "Never"

// Discoverer lists the images a recipe deploys. *mirror.Lister satisfies it.
type Discoverer interface {
	Discover(ctx context.Context, rec *recipe.RecipeResult) (*mirror.MirrorList, error)
}

// Resolver looks up digests and the platforms behind them.
// *oci.ImageResolver satisfies it.
type Resolver interface {
	ResolveAll(ctx context.Context, refs []string) []oci.ImageDigest
	Platforms(ctx context.Context, ref string) ([]oci.ImagePlatform, error)
}

// Assessment is the image inventory of one resolved recipe and the scan
// results matched to it.
//
// ResolvedAt is when the registry was asked for digests and platforms, and is
// zero for an offline assessment, whose digests come only from the recipe's
// references, the scans and an earlier assessment. PriorResolvedAt is when
// that earlier assessment asked the registry, set when a digest came from it.
// MinSeverity is the lowest severity a matched
// scan's findings list, or empty for every finding. UnmatchedScans lists,
// without their findings, the scans that match no recipe image.
type Assessment struct {
	APIVersion      string      `json:"apiVersion" yaml:"apiVersion"`
	Kind            string      `json:"kind" yaml:"kind"`
	Criteria        string      `json:"criteria,omitempty" yaml:"criteria,omitempty"`
	PlatformSource  string      `json:"platformSource" yaml:"platformSource"`
	Offline         bool        `json:"offline,omitempty" yaml:"offline,omitempty"`
	MinSeverity     string      `json:"minSeverity,omitempty" yaml:"minSeverity,omitempty"`
	ResolvedAt      time.Time   `json:"resolvedAt,omitzero" yaml:"resolvedAt,omitempty"`
	PriorResolvedAt time.Time   `json:"priorResolvedAt,omitzero" yaml:"priorResolvedAt,omitempty"`
	Coverage        Coverage    `json:"coverage" yaml:"coverage"`
	Components      []Component `json:"components" yaml:"components"`
	Images          []Image     `json:"images" yaml:"images"`
	UnmatchedScans  []Scan      `json:"unmatchedScans,omitempty" yaml:"unmatchedScans,omitempty"`
}

// Component is one deployed component, in discovery order. Problems holds its
// discovery warnings and why its required platforms are unknown, if they are.
type Component struct {
	Name      string   `json:"name" yaml:"name"`
	Images    []string `json:"images,omitempty" yaml:"images,omitempty"`
	Platforms []string `json:"platforms,omitempty" yaml:"platforms,omitempty"`
	Problems  []string `json:"problems,omitempty" yaml:"problems,omitempty"`
}

// Image is one image reference and every component that deploys it.
// RequiredPlatforms is the union of those components' platforms. Platforms is
// nil when it was not read and empty when the image publishes none, and
// MissingPlatforms is set only when it was read. UnscannedPlatforms is set
// only when scan results were given. Problems says why a digest or platform
// list is absent. NodeProvided marks an image every use runs with
// imagePullPolicy Never: the node already holds it, so no registry is asked
// about it and the gaps that follow do not make coverage incomplete.
type Image struct {
	Reference          string              `json:"reference" yaml:"reference"`
	Components         []string            `json:"components" yaml:"components"`
	NodeProvided       bool                `json:"nodeProvided,omitempty" yaml:"nodeProvided,omitempty"`
	Uses               []Use               `json:"uses,omitempty" yaml:"uses,omitempty"`
	RequiredPlatforms  []string            `json:"requiredPlatforms,omitempty" yaml:"requiredPlatforms,omitempty"`
	Digest             string              `json:"digest,omitempty" yaml:"digest,omitempty"`
	DigestSource       string              `json:"digestSource,omitempty" yaml:"digestSource,omitempty"`
	Platforms          []oci.ImagePlatform `json:"platforms,omitempty" yaml:"platforms,omitempty"`
	MissingPlatforms   []string            `json:"missingPlatforms,omitempty" yaml:"missingPlatforms,omitempty"`
	UnscannedPlatforms []string            `json:"unscannedPlatforms,omitempty" yaml:"unscannedPlatforms,omitempty"`
	Scans              []Scan              `json:"scans,omitempty" yaml:"scans,omitempty"`
	Problems           []string            `json:"problems,omitempty" yaml:"problems,omitempty"`
}

// Use is where a component deploys an image: its discovery source (one of
// the mirror.Source values) and, for a chart or manifest, the document's kind,
// name and Helm hook, and the imagePullPolicy of the container that names it.
// The use of a manifest container's image that image extraction does not find,
// such as one with no tag, digest or registry host, has only Component and
// Source.
type Use struct {
	Component  string `json:"component" yaml:"component"`
	Source     string `json:"source" yaml:"source"`
	Kind       string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Name       string `json:"name,omitempty" yaml:"name,omitempty"`
	Hook       string `json:"hook,omitempty" yaml:"hook,omitempty"`
	PullPolicy string `json:"pullPolicy,omitempty" yaml:"pullPolicy,omitempty"`
}

// Coverage counts what the assessment could not establish. The image counts
// are over images, and an unresolved image is also unchecked. A node-provided
// image is counted only as NodeProvided. UnscannedPlatforms counts required
// image platforms no scan covers, and is zero when no scan results were given.
type Coverage struct {
	Images               int      `json:"images" yaml:"images"`
	NodeProvided         int      `json:"nodeProvided" yaml:"nodeProvided"`
	Digests              int      `json:"digests" yaml:"digests"`
	Unresolved           int      `json:"unresolved" yaml:"unresolved"`
	UncheckedPlatforms   int      `json:"uncheckedPlatforms" yaml:"uncheckedPlatforms"`
	MissingPlatforms     int      `json:"missingPlatforms" yaml:"missingPlatforms"`
	Scans                int      `json:"scans" yaml:"scans"`
	UnmatchedScans       int      `json:"unmatchedScans" yaml:"unmatchedScans"`
	UnscannedPlatforms   int      `json:"unscannedPlatforms" yaml:"unscannedPlatforms"`
	IncompleteComponents []string `json:"incompleteComponents,omitempty" yaml:"incompleteComponents,omitempty"`
}

// Complete reports whether every image has a digest and publishes every
// required platform, every required platform was scanned when scans were
// given, and no component recorded a problem. A scan that matches no recipe
// image does not make it incomplete.
func (c Coverage) Complete() bool {
	return len(c.IncompleteComponents) == 0 && c.Unresolved == 0 && c.UncheckedPlatforms == 0 &&
		c.MissingPlatforms == 0 && c.UnscannedPlatforms == 0
}

// Option configures an Assessor.
type Option func(*Assessor)

// WithPlatforms replaces the platforms derived from the recipe, such as
// linux/arm64, for every component.
func WithPlatforms(platforms ...string) Option {
	return func(a *Assessor) {
		a.platforms = append([]string(nil), platforms...)
	}
}

// WithOffline asks no registry: digests come only from references that carry
// one, and no platform is checked.
func WithOffline() Option {
	return func(a *Assessor) {
		a.offline = true
	}
}

// WithScans matches scan results to the recipe's images. Given at all, even
// empty, it makes every required platform without a scan count as unscanned.
func WithScans(scans ...*Scan) Option {
	return func(a *Assessor) {
		a.scanInput = true
		for _, s := range scans {
			if s != nil {
				a.scans = append(a.scans, s)
			}
		}
	}
}

// WithMinSeverity lists only findings at or above severity (negligible, low,
// medium, high or critical, any case). A scan's Counts still cover every
// severity, and a finding the scanner could not rate stays listed. Empty lists
// every finding.
func WithMinSeverity(severity string) Option {
	return func(a *Assessor) {
		a.minSeverity = severity
	}
}

// WithDigestsFrom reuses the digests an earlier assessment of the same recipe
// looked up in a registry, such as the inventory a scan plan was made from, so
// a tag that fails to resolve again or has moved since keeps the digest that
// was planned and scanned. A reference that carries a digest keeps its own,
// and a platform list is reused for the same digest. Only the images left
// without a digest are looked up, and the images whose digest has no platform
// list have it listed by digest. Assess refuses an assessment of other
// criteria, or one that records a digest that does not parse.
func WithDigestsFrom(prior *Assessment) Option {
	return func(a *Assessor) {
		a.prior = prior
	}
}

// WithClock sets the time ResolvedAt records.
func WithClock(now func() time.Time) Option {
	return func(a *Assessor) {
		a.now = now
	}
}

// Assessor builds assessments. Create one with NewAssessor.
type Assessor struct {
	discoverer      Discoverer
	resolver        Resolver
	platforms       []string
	offline         bool
	scans           []*Scan
	scanInput       bool
	minSeverity     string
	prior           *Assessment
	now             func() time.Time
	componentConfig func(*recipe.RecipeResult) (func(string) *recipe.ComponentConfig, error)
}

// NewAssessor returns an Assessor that lists images with d and looks up
// digests and platforms with r.
func NewAssessor(d Discoverer, r Resolver, opts ...Option) *Assessor {
	a := &Assessor{
		discoverer:      d,
		resolver:        r,
		now:             time.Now,
		componentConfig: registryConfig,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

func registryConfig(rec *recipe.RecipeResult) (func(string) *recipe.ComponentConfig, error) {
	registry, err := recipe.GetComponentRegistryFor(rec.DataProvider())
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "load component registry")
	}
	return registry.Get, nil
}

// Assess builds rec's assessment. Discovery errors and an ended ctx fail it;
// a digest or platform lookup that fails is recorded on its image instead.
func (a *Assessor) Assess(ctx context.Context, rec *recipe.RecipeResult) (*Assessment, error) {
	if rec == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe is required to assess images")
	}
	minSeverity, err := ParseSeverity(a.minSeverity)
	if err != nil {
		return nil, err
	}
	list, err := a.discoverer.Discover(ctx, rec)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "discover recipe images")
	}
	configFor, err := a.componentConfig(rec)
	if err != nil {
		return nil, err
	}
	var accelerator recipe.CriteriaAcceleratorType
	if rec.Criteria != nil {
		accelerator = rec.Criteria.Accelerator
	}

	out := &Assessment{
		APIVersion:     APIVersion,
		Kind:           Kind,
		Criteria:       list.Metadata.Criteria,
		PlatformSource: PlatformSourceRecipe,
		Offline:        a.offline,
		MinSeverity:    minSeverity,
	}
	if len(a.platforms) > 0 {
		out.PlatformSource = PlatformSourceOverride
	}
	if a.prior != nil && a.prior.Criteria != out.Criteria {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the assessment to reuse digests from is of criteria %q, not this recipe's %q", a.prior.Criteria, out.Criteria))
	}
	byRef := map[string]*Image{}
	for _, ci := range list.Components {
		platforms, problem := requiredPlatforms(ci.Component, accelerator, configFor, a.platforms)
		comp := Component{
			Name:      ci.Component,
			Images:    slices.Clone(ci.Images),
			Platforms: platforms,
			Problems:  slices.Clone(ci.Warnings),
		}
		if problem != "" {
			comp.Problems = append(comp.Problems, problem)
		}
		out.Components = append(out.Components, comp)
		for _, ref := range ci.Images {
			img, seen := byRef[ref]
			if !seen {
				img = &Image{Reference: ref}
				byRef[ref] = img
			}
			img.Components = append(img.Components, ci.Component)
			img.RequiredPlatforms = append(img.RequiredPlatforms, platforms...)
			for _, use := range ci.Uses[ref] {
				img.Uses = append(img.Uses, Use{Component: ci.Component, Source: use.Source,
					Kind: use.Kind, Name: use.Name, Hook: use.Hook, PullPolicy: use.PullPolicy})
			}
		}
	}
	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	images := make([]Image, 0, len(refs))
	for _, ref := range refs {
		img := byRef[ref]
		slices.Sort(img.Components)
		slices.SortFunc(img.Uses, func(x, y Use) int {
			return slices.Compare([]string{x.Component, x.Source, x.Kind, x.Name, x.Hook, x.PullPolicy},
				[]string{y.Component, y.Source, y.Kind, y.Name, y.Hook, y.PullPolicy})
		})
		slices.Sort(img.RequiredPlatforms)
		img.RequiredPlatforms = slices.Compact(img.RequiredPlatforms)
		img.NodeProvided = nodeProvided(img.Uses)
		images = append(images, *img)
	}

	pinNodeProvided(images)
	if a.prior != nil {
		reused, reuseErr := reuseDigests(images, a.prior)
		if reuseErr != nil {
			return nil, reuseErr
		}
		if reused {
			out.PriorResolvedAt = a.prior.ResolvedAt
		}
	}
	if a.offline {
		pinOffline(images)
		reusePlatforms(images, a.prior)
	} else {
		out.ResolvedAt = a.now()
		a.resolve(ctx, images)
		reusePlatforms(images, a.prior)
		a.listPlatforms(ctx, images)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "assess recipe images")
		}
	}
	out.UnmatchedScans = matchScans(images, filterFindings(a.scans, minSeverity))
	for i := range images {
		images[i].MissingPlatforms = missingPlatforms(images[i])
		if a.scanInput && !images[i].NodeProvided {
			images[i].UnscannedPlatforms = unscannedPlatforms(images[i])
			images[i].Problems = append(images[i].Problems, scanProblems(images[i])...)
		}
	}
	out.Images = images
	out.Coverage = coverage(out.Components, images)
	out.Coverage.Scans = len(a.scans)
	out.Coverage.UnmatchedScans = len(out.UnmatchedScans)
	return out, nil
}

// matchScans attaches each scan to every image whose digest it records,
// whether the index's or one of its platform manifests'. A scan matching none
// is attached to the images without a digest whose reference it was given,
// which then take the digest the scan records. A node-provided image matches by
// digest only: nothing else ties a scan to the node's copy. It returns the scans
// that match no image, without their findings.
func matchScans(images []Image, scans []*Scan) []Scan {
	var unmatched []Scan
	for _, s := range scans {
		digests := scanDigests(s)
		matched := false
		for i := range images {
			if images[i].Digest != "" && recordsDigest(images[i], digests) {
				images[i].Scans = append(images[i].Scans, matchedScan(s, MatchedByDigest))
				matched = true
			}
		}
		if !matched {
			for i := range images {
				if images[i].NodeProvided || images[i].Digest != "" || !sameReference(images[i].Reference, s.Reference) {
					continue
				}
				images[i].Scans = append(images[i].Scans, matchedScan(s, MatchedByReference))
				if d := scanDigest(s); d != "" {
					images[i].Digest, images[i].DigestSource = d, DigestSourceScan
				}
				matched = true
			}
		}
		if !matched {
			u := *s
			u.Findings, u.Counts = nil, nil
			unmatched = append(unmatched, u)
		}
	}
	for i := range images {
		slices.SortFunc(images[i].Scans, func(x, y Scan) int {
			return slices.Compare([]string{x.Platform, x.Scanner, x.Name}, []string{y.Platform, y.Scanner, y.Name})
		})
	}
	slices.SortFunc(unmatched, func(x, y Scan) int { return strings.Compare(x.Name, y.Name) })
	return unmatched
}

// filterFindings returns copies of scans listing only findings at or above
// min, leaving the caller's scans as they were.
func filterFindings(scans []*Scan, min string) []*Scan {
	if min == "" {
		return scans
	}
	out := make([]*Scan, 0, len(scans))
	for _, s := range scans {
		c := *s
		c.Findings = nil
		for _, f := range s.Findings {
			if atLeast(f.Severity, min) {
				c.Findings = append(c.Findings, f)
			}
		}
		out = append(out, &c)
	}
	return out
}

func matchedScan(s *Scan, by string) Scan {
	m := *s
	m.MatchedBy = by
	return m
}

// scanDigests returns the digests a scan records: its manifest's and each
// repository digest's.
func scanDigests(s *Scan) []string {
	var out []string
	if s.ManifestDigest != "" {
		out = append(out, s.ManifestDigest)
	}
	for _, rd := range s.RepoDigests {
		if _, d, ok := strings.Cut(rd, "@"); ok {
			out = append(out, d)
		}
	}
	return out
}

// scanDigest returns the digest an image takes from a scan matched by
// reference: the repository digest, which for a multi-platform image is the
// index's, or else the manifest's.
func scanDigest(s *Scan) string {
	for _, rd := range s.RepoDigests {
		if _, d, ok := strings.Cut(rd, "@"); ok {
			return d
		}
	}
	return s.ManifestDigest
}

func recordsDigest(img Image, digests []string) bool {
	if slices.Contains(digests, img.Digest) {
		return true
	}
	return slices.ContainsFunc(img.Platforms, func(p oci.ImagePlatform) bool {
		return slices.Contains(digests, p.Digest)
	})
}

// sameReference reports whether a and b name the same image as a container
// runtime reads them, so busybox is docker.io/library/busybox:latest.
func sameReference(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	na, errA := reference.ParseDockerRef(a)
	nb, errB := reference.ParseDockerRef(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return na.String() == nb.String()
}

// unscannedPlatforms returns the required platforms no scan of img covers. A
// scan of a variant covers its platform.
func unscannedPlatforms(img Image) []string {
	var out []string
	for _, want := range img.RequiredPlatforms {
		covered := slices.ContainsFunc(img.Scans, func(s Scan) bool {
			return slices.ContainsFunc(creditedPlatforms(img, s), func(p string) bool { return samePlatform(p, want) })
		})
		if !covered {
			out = append(out, want)
		}
	}
	return out
}

// creditedPlatforms returns the platforms a scan of img establishes. Once the
// image's platform manifests are known, that is the platform whose manifest
// the scan read, whatever its label says. Until then the label is all there
// is to go on.
func creditedPlatforms(img Image, s Scan) []string {
	if img.Platforms == nil {
		if s.Platform == "" {
			return nil
		}
		return []string{s.Platform}
	}
	var out []string
	for _, p := range img.Platforms {
		if s.ManifestDigest != "" && p.Digest == s.ManifestDigest {
			out = append(out, p.Platform)
		}
	}
	return out
}

// samePlatform reports whether a and b name one platform, a variant matching
// the platform it refines.
func samePlatform(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// scanProblems says, for each scan of img whose manifest is checked against
// the image's platform manifests, when that manifest is none of them or is
// another platform's than the scan's label claims.
func scanProblems(img Image) []string {
	if img.Platforms == nil {
		return nil
	}
	var out []string
	for _, s := range img.Scans {
		credited := creditedPlatforms(img, s)
		switch {
		case len(credited) == 0:
			out = append(out, fmt.Sprintf("scan %s read manifest %s, which is not a platform manifest of this image, "+
				"so it covers no platform", s.Name, s.ManifestDigest))
		case s.Platform != "" && !slices.ContainsFunc(credited, func(p string) bool { return samePlatform(p, s.Platform) }):
			out = append(out, fmt.Sprintf("scan %s labels its platform %s, but the manifest it read is this image's %s, "+
				"so it covers %s", s.Name, s.Platform, strings.Join(credited, ", "), strings.Join(credited, ", ")))
		}
	}
	return out
}

// requiredPlatforms returns the platforms a component's images must publish.
// A component the registry schedules only on accelerated nodes needs the
// accelerator's architecture, one scheduled only on system nodes needs
// systemPlatform, and one with both, neither or no registry entry can land on
// either. problem says why the accelerated platform is unknown, if it is.
func requiredPlatforms(component string, accelerator recipe.CriteriaAcceleratorType,
	configFor func(string) *recipe.ComponentConfig, override []string) ([]string, string) {

	if len(override) > 0 {
		out := slices.Clone(override)
		slices.Sort(out)
		return slices.Compact(out), ""
	}
	system, accelerated := true, true
	if cfg := configFor(component); cfg != nil {
		onSystem := placed(cfg.NodeScheduling.System)
		onAccelerated := placed(cfg.NodeScheduling.Accelerated)
		if onSystem != onAccelerated {
			system, accelerated = onSystem, onAccelerated
		}
	}
	var out []string
	if system {
		out = append(out, systemPlatform)
	}
	var problem string
	if accelerated {
		if arch := mirror.ArchitectureForAccelerator(accelerator); arch != "" {
			out = append(out, "linux/"+arch)
		} else {
			problem = fmt.Sprintf("accelerator %q names no node architecture; set the platforms to check", accelerator)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), problem
}

func placed(p recipe.SchedulingPaths) bool {
	return len(p.NodeSelectorPaths) > 0 || len(p.TolerationPaths) > 0
}

// nodeProvided reports whether every use runs the image with imagePullPolicy
// Never, so the kubelet never pulls it.
func nodeProvided(uses []Use) bool {
	return len(uses) > 0 && !slices.ContainsFunc(uses, func(u Use) bool { return u.PullPolicy != pullPolicyNever })
}

// pinNodeProvided keeps the digest a node-provided image's reference carries.
// No registry is asked about such an image.
func pinNodeProvided(images []Image) {
	for i := range images {
		if !images[i].NodeProvided {
			continue
		}
		if d, ok := referenceDigest(images[i].Reference); ok {
			images[i].Digest, images[i].DigestSource = d, DigestSourceReference
		}
	}
}

// reuseDigests gives each reference that carries a digest that digest, and
// each other image the digest prior looked up in a registry for its reference,
// neither with a registry request. It reports whether it reused a looked-up
// digest. Every digest prior records must parse.
func reuseDigests(images []Image, prior *Assessment) (bool, error) {
	byRef := make(map[string]Image, len(prior.Images))
	for _, p := range prior.Images {
		if p.Digest != "" {
			if _, err := digest.Parse(p.Digest); err != nil {
				return false, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"the assessment to reuse digests from records invalid digest %q for %s", p.Digest, p.Reference), err)
			}
		}
		byRef[p.Reference] = p
	}
	reused := false
	for i := range images {
		if images[i].NodeProvided {
			continue
		}
		if d, ok := referenceDigest(images[i].Reference); ok {
			images[i].Digest, images[i].DigestSource = d, DigestSourceReference
			continue
		}
		if p, ok := byRef[images[i].Reference]; ok && p.Digest != "" && p.DigestSource == DigestSourceRegistry {
			images[i].Digest, images[i].DigestSource = p.Digest, DigestSourceAssessment
			reused = true
		}
	}
	return reused, nil
}

// referenceDigest returns the digest ref carries, if it parses and carries one.
func referenceDigest(ref string) (string, bool) {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return "", false
	}
	digested, ok := named.(reference.Digested)
	if !ok {
		return "", false
	}
	return digested.Digest().String(), true
}

// reusePlatforms gives each image with a digest and no platform list the list
// prior recorded for that digest. A digest names one image index, so its list
// cannot have changed.
func reusePlatforms(images []Image, prior *Assessment) {
	if prior == nil {
		return
	}
	byDigest := map[string][]oci.ImagePlatform{}
	for _, p := range prior.Images {
		if p.Digest != "" && p.Platforms != nil {
			byDigest[p.Digest] = p.Platforms
		}
	}
	for i := range images {
		if images[i].Digest == "" || images[i].NodeProvided || images[i].Platforms != nil {
			continue
		}
		if platforms, ok := byDigest[images[i].Digest]; ok {
			images[i].Platforms = slices.Clone(platforms)
		}
	}
}

// pinOffline keeps the digests the references carry and marks the rest as
// not looked up.
func pinOffline(images []Image) {
	for i := range images {
		if images[i].NodeProvided || images[i].Digest != "" {
			continue
		}
		named, err := reference.ParseDockerRef(images[i].Reference)
		if err != nil {
			images[i].Problems = append(images[i].Problems, "invalid image reference: "+err.Error())
			continue
		}
		if digested, ok := named.(reference.Digested); ok {
			images[i].Digest, images[i].DigestSource = digested.Digest().String(), DigestSourceReference
			continue
		}
		images[i].Problems = append(images[i].Problems, "digest not looked up: offline")
	}
}

func (a *Assessor) resolve(ctx context.Context, images []Image) {
	var refs []string
	var at []int
	for i := range images {
		if !images[i].NodeProvided && images[i].Digest == "" {
			refs = append(refs, images[i].Reference)
			at = append(at, i)
		}
	}
	for j, result := range a.resolver.ResolveAll(ctx, refs) {
		i := at[j]
		if result.Err != nil {
			images[i].Problems = append(images[i].Problems, result.Err.Error())
			continue
		}
		images[i].Digest, images[i].DigestSource = result.Digest, DigestSourceRegistry
		if named, err := reference.ParseDockerRef(refs[j]); err == nil {
			if _, pinned := named.(reference.Digested); pinned {
				images[i].DigestSource = DigestSourceReference
			}
		}
	}
}

func (a *Assessor) listPlatforms(ctx context.Context, images []Image) {
	var g errgroup.Group
	g.SetLimit(defaults.ImageDigestLookupConcurrency)
	for i := range images {
		if images[i].Digest == "" || images[i].NodeProvided || images[i].Platforms != nil {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		pinned, err := withDigest(images[i].Reference, images[i].Digest)
		if err != nil {
			images[i].Problems = append(images[i].Problems, err.Error())
			continue
		}
		g.Go(func() error {
			platforms, listErr := a.resolver.Platforms(ctx, pinned)
			if listErr != nil {
				images[i].Problems = append(images[i].Problems, listErr.Error())
				return nil
			}
			if platforms == nil {
				platforms = []oci.ImagePlatform{}
			}
			images[i].Platforms = platforms
			return nil
		})
	}
	// Every goroutine returns nil, so Wait only waits.
	_ = g.Wait()
}

// withDigest returns ref's repository pinned to d, dropping any tag.
func withDigest(ref, d string) (string, error) {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "invalid image reference "+ref, err)
	}
	parsed, err := digest.Parse(d)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "invalid digest "+d+" for "+ref, err)
	}
	pinned, err := reference.WithDigest(reference.TrimNamed(named), parsed)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "pin "+ref+" to "+d, err)
	}
	return pinned.String(), nil
}

// missingPlatforms returns the required platforms img does not publish, or
// none when its platforms were not read. A variant satisfies its platform:
// linux/arm64/v8 publishes linux/arm64.
func missingPlatforms(img Image) []string {
	if img.Platforms == nil {
		return nil
	}
	var missing []string
	for _, want := range img.RequiredPlatforms {
		published := slices.ContainsFunc(img.Platforms, func(p oci.ImagePlatform) bool {
			return p.Platform == want || strings.HasPrefix(p.Platform, want+"/")
		})
		if !published {
			missing = append(missing, want)
		}
	}
	return missing
}

func coverage(components []Component, images []Image) Coverage {
	c := Coverage{Images: len(images)}
	for _, comp := range components {
		if len(comp.Problems) > 0 {
			c.IncompleteComponents = append(c.IncompleteComponents, comp.Name)
		}
	}
	for _, img := range images {
		switch {
		case img.NodeProvided:
			c.NodeProvided++
		case img.Digest == "":
			c.Unresolved++
			c.UncheckedPlatforms++
		case img.Platforms == nil:
			c.Digests++
			c.UncheckedPlatforms++
		default:
			c.Digests++
		}
		if len(img.MissingPlatforms) > 0 {
			c.MissingPlatforms++
		}
		c.UnscannedPlatforms += len(img.UnscannedPlatforms)
	}
	return c
}
