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
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
)

// Where an image's digest came from.
const (
	DigestSourceReference = "reference"
	DigestSourceRegistry  = "registry"
)

// Where the required platforms came from.
const (
	PlatformSourceRecipe   = "recipe"
	PlatformSourceOverride = "override"
)

// systemPlatform is the platform assumed for system nodes, which a recipe
// does not name.
const systemPlatform = "linux/amd64"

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

// Assessment is the image inventory of one resolved recipe.
//
// ResolvedAt is when the registry was asked for digests and platforms, and is
// zero for an offline assessment, whose digests come only from the recipe's
// references.
type Assessment struct {
	Criteria       string
	PlatformSource string
	Offline        bool
	ResolvedAt     time.Time
	Components     []Component
	Images         []Image
	Coverage       Coverage
}

// Component is one deployed component, in discovery order. Problems holds its
// discovery warnings and why its required platforms are unknown, if they are.
type Component struct {
	Name      string
	Images    []string
	Platforms []string
	Problems  []string
}

// Image is one image reference and every component that deploys it.
// RequiredPlatforms is the union of those components' platforms. Platforms is
// nil when it was not read and empty when the image publishes none, and
// MissingPlatforms is set only when it was read. Problems says why a digest or
// platform list is absent.
type Image struct {
	Reference         string
	Components        []string
	RequiredPlatforms []string
	Digest            string
	DigestSource      string
	Platforms         []oci.ImagePlatform
	MissingPlatforms  []string
	Problems          []string
}

// Coverage counts what the assessment could not establish. Every count is
// over images, and an unresolved image is also unchecked.
type Coverage struct {
	Images               int
	Digests              int
	Unresolved           int
	UncheckedPlatforms   int
	MissingPlatforms     int
	IncompleteComponents []string
}

// Complete reports whether every image has a digest and publishes every
// required platform, and no component recorded a problem.
func (c Coverage) Complete() bool {
	return len(c.IncompleteComponents) == 0 && c.Unresolved == 0 && c.UncheckedPlatforms == 0 && c.MissingPlatforms == 0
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

	out := &Assessment{Criteria: list.Metadata.Criteria, PlatformSource: PlatformSourceRecipe, Offline: a.offline}
	if len(a.platforms) > 0 {
		out.PlatformSource = PlatformSourceOverride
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
		slices.Sort(img.RequiredPlatforms)
		img.RequiredPlatforms = slices.Compact(img.RequiredPlatforms)
		images = append(images, *img)
	}

	if a.offline {
		pinOffline(images)
	} else {
		out.ResolvedAt = a.now()
		a.resolve(ctx, images)
		a.listPlatforms(ctx, images)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "assess recipe images")
		}
	}
	for i := range images {
		images[i].MissingPlatforms = missingPlatforms(images[i])
	}
	out.Images = images
	out.Coverage = coverage(out.Components, images)
	return out, nil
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

// pinOffline keeps the digests the references carry and marks the rest as
// not looked up.
func pinOffline(images []Image) {
	for i := range images {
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
	refs := make([]string, len(images))
	for i := range images {
		refs[i] = images[i].Reference
	}
	for i, result := range a.resolver.ResolveAll(ctx, refs) {
		if result.Err != nil {
			images[i].Problems = append(images[i].Problems, result.Err.Error())
			continue
		}
		images[i].Digest, images[i].DigestSource = result.Digest, DigestSourceRegistry
		if named, err := reference.ParseDockerRef(refs[i]); err == nil {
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
		if images[i].Digest == "" {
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
	}
	return c
}
