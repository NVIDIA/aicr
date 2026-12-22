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

package aicr

import (
	"context"
	"io"

	"aicr.run/pkg/assess"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/oci"
)

// ImageAssessment is the document Assess returns, the ImageAssessment kind at
// aicr.run/v1beta1. It is a transparent alias of pkg/assess.Assessment, whose
// JSON and YAML tags are the document's shape.
type ImageAssessment = assess.Assessment

// ImageScan is one scanner result for one image platform, as ReadGrypeScan
// returns it. It is a transparent alias of pkg/assess.Scan.
type ImageScan = assess.Scan

// ReadGrypeScan reads one Grype JSON result (grype -o json) of a container
// image. name labels the scan in the assessment, such as its file name. It
// reads at most defaults.ScanResultBytes and returns an ErrCodeInvalidRequest
// error for input that is larger, does not decode, scans anything but an
// image, or names no image digest.
func ReadGrypeScan(name string, r io.Reader) (*ImageScan, error) {
	return assess.ReadGrypeScan(name, r)
}

// ReadImageAssessment reads one ImageAssessment document, JSON or YAML, as
// Assess returns it and aicr assess writes it, such as an inventory to pass to
// WithAssessDigestsFrom. name labels it in errors, such as its file name. It
// reads at most defaults.ImageAssessmentBytes and returns an
// ErrCodeInvalidRequest error for input that is larger, does not decode, is
// not one document, carries another kind or apiVersion, or has a field the
// kind does not define.
func ReadImageAssessment(name string, r io.Reader) (*ImageAssessment, error) {
	return assess.ReadAssessment(name, r)
}

// AssessOption configures Assess.
type AssessOption func(*assessOptions)

type assessOptions struct {
	platforms   []string
	offline     bool
	scans       []*ImageScan
	scansSet    bool
	minSeverity string
	prior       *ImageAssessment
}

// WithAssessPlatforms replaces the platforms derived from the recipe, such as
// linux/arm64, for every component. Without it, components on accelerated
// nodes need the accelerator's architecture and the rest need linux/amd64.
func WithAssessPlatforms(platforms ...string) AssessOption {
	return func(o *assessOptions) {
		o.platforms = append(o.platforms, platforms...)
	}
}

// WithAssessOffline makes no image registry request. Digests come only from
// image references that carry one and from matched scans, and no platform is
// checked. Charts still render as MirrorInventory renders them, which can reach
// their repositories.
func WithAssessOffline() AssessOption {
	return func(o *assessOptions) {
		o.offline = true
	}
}

// WithAssessScans matches scan results to the recipe's images. Given at all,
// even empty, it makes every required platform that no scan covers count
// against the assessment's coverage.
func WithAssessScans(scans ...*ImageScan) AssessOption {
	return func(o *assessOptions) {
		o.scansSet = true
		o.scans = append(o.scans, scans...)
	}
}

// WithAssessMinSeverity lists only the findings at or above severity
// (negligible, low, medium, high or critical, any case) in each matched scan.
// The scan's per-severity counts still cover every finding, and a finding the
// scanner could not rate stays listed. Without it every finding is listed;
// aicr assess defaults to high.
func WithAssessMinSeverity(severity string) AssessOption {
	return func(o *assessOptions) {
		o.minSeverity = severity
	}
}

// WithAssessDigestsFrom reuses the digests an earlier assessment of the same
// recipe looked up in a registry, and its platform lists for those digests, so
// a tag that fails to resolve again or has moved since keeps the digest that
// was planned and scanned. A reference that carries a digest keeps its own.
// Only what is left without a digest is looked up. Assess refuses an
// assessment of other criteria, or one that records a digest that does not
// parse.
func WithAssessDigestsFrom(prior *ImageAssessment) AssessOption {
	return func(o *assessOptions) {
		o.prior = prior
	}
}

// Assess builds the image assessment of a resolved recipe: every image it
// deploys with the components that use it and how, the platforms the recipe's
// nodes need, each image's digest and published platforms, and the scan
// results matched to it. It runs no scanner.
//
// Unless offline, it asks each image's registry for its digest and platforms
// with the caller's Docker or Podman credentials. A lookup that fails is
// recorded on its image; the assessment's Coverage says what could not be
// established. Discovery renders every chart, so the call is bounded by
// defaults.ImageAssessmentTimeout as well as ctx.
func (c *Client) Assess(ctx context.Context, rec *RecipeResult, opts ...AssessOption) (*ImageAssessment, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if rec == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe is required to assess images")
	}
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	settings := &assessOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(settings)
		}
	}
	internal := rec.Resolved()
	if internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe could not be read")
	}

	ctx, cancel := context.WithTimeout(ctx, defaults.ImageAssessmentTimeout)
	defer cancel()

	lister := mirror.NewLister(
		mirror.WithVersion(c.version),
		mirror.WithKubeVersion(mirror.KubeVersionFromConstraints(internal.Constraints)),
	)
	assessOpts := []assess.Option{
		assess.WithPlatforms(settings.platforms...),
		assess.WithMinSeverity(settings.minSeverity),
	}
	if settings.offline {
		assessOpts = append(assessOpts, assess.WithOffline())
	}
	if settings.scansSet {
		assessOpts = append(assessOpts, assess.WithScans(settings.scans...))
	}
	if settings.prior != nil {
		assessOpts = append(assessOpts, assess.WithDigestsFrom(settings.prior))
	}
	return assess.NewAssessor(lister, oci.NewImageResolver(), assessOpts...).Assess(ctx, internal)
}
