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
	"reflect"
	"slices"
	"testing"
	"time"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/mirror"
)

var (
	inventoryTime = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	assessTime    = time.Date(2026, 12, 21, 12, 30, 0, 0, time.UTC)
)

// inventory is the earlier assessment the scan pipeline planned its scans
// from: every image of discovered(), resolved by discoveredResolver.
func inventory(t *testing.T) *Assessment {
	t.Helper()
	a, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver()).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	return a
}

func later() Option { return WithClock(func() time.Time { return assessTime }) }

// The pilot's assess step looked every tag up again: one timed out and its
// completed scan went unmatched (#4650). Reusing the inventory's digests keeps
// the plan, the scans and the report on the same images, even after a tag
// moves, and asks the registry only about what the inventory lacks.
func TestAssessDigestsFrom(t *testing.T) {
	const (
		movedTag = "nvcr.io/nvidia/gpu-operator:v26.10.1"
		timedOut = "registry.example/amd-only:v1"
		private  = "quay.io/jetstack/private:v1"
		pinned   = "registry.example/shared@" + pinnedDigest
	)
	prior := inventory(t)
	res := &fakeResolver{digests: map[string]string{movedTag: amdOnly}}
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, later(), WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}

	for _, ref := range []string{movedTag, timedOut} {
		img, was := imageByRef(t, got, ref), imageByRef(t, prior, ref)
		if img.Digest != was.Digest || img.DigestSource != DigestSourceAssessment {
			t.Errorf("%s = %s from %q, want the inventory's %s from the assessment", ref, img.Digest, img.DigestSource, was.Digest)
		}
		if !reflect.DeepEqual(img.Platforms, was.Platforms) || len(img.Problems) != 0 {
			t.Errorf("%s platforms %v, problems %v; want the inventory's %v and none", ref, img.Platforms, img.Problems, was.Platforms)
		}
	}
	if img := imageByRef(t, got, pinned); img.DigestSource != DigestSourceReference {
		t.Errorf("pinned digest source = %q, want reference", img.DigestSource)
	}
	if want := []string{private}; !reflect.DeepEqual(res.resolved, want) {
		t.Errorf("resolved %v, want only %v, the one image the inventory has no digest for", res.resolved, want)
	}
	if len(res.listed) != 0 {
		t.Errorf("listed platforms of %v; the inventory already listed every digest", res.listed)
	}
	if !got.PriorResolvedAt.Equal(inventoryTime) || !got.ResolvedAt.Equal(assessTime) {
		t.Errorf("priorResolvedAt = %v, resolvedAt = %v; want %v and %v", got.PriorResolvedAt, got.ResolvedAt, inventoryTime, assessTime)
	}
	want := Coverage{Images: 4, Digests: 3, Unresolved: 1, UncheckedPlatforms: 1, MissingPlatforms: 1}
	if !reflect.DeepEqual(got.Coverage, want) {
		t.Errorf("coverage = %+v, want %+v, the inventory's", got.Coverage, want)
	}
}

func TestAssessDigestsFromOtherCriteria(t *testing.T) {
	prior := inventory(t)
	prior.Criteria = "service=eks, accelerator=h100"
	list := discovered()
	list.Metadata.Criteria = "service=gke, accelerator=h100"
	got, err := newTestAssessor(fakeDiscoverer{list: list}, discoveredResolver(), WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if got != nil {
		t.Errorf("assessed %+v against another recipe's digests", got)
	}
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `"service=eks, accelerator=h100"`)
}

// Offline, the inventory's digests and platforms still apply: the registry is
// asked nothing, and only what the inventory lacks stays unchecked.
func TestAssessDigestsFromOffline(t *testing.T) {
	prior := inventory(t)
	res := discoveredResolver()
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, WithOffline(), WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if len(res.resolved)+len(res.listed) != 0 {
		t.Errorf("offline run asked the registry: resolved %v, listed %v", res.resolved, res.listed)
	}
	if op := imageByRef(t, got, "nvcr.io/nvidia/gpu-operator:v26.10.1"); op.Digest != indexDigest || op.Platforms == nil {
		t.Errorf("operator = %+v, want the inventory's digest and platforms", op)
	}
	if got.Coverage.UncheckedPlatforms != 1 || got.Coverage.Unresolved != 1 {
		t.Errorf("coverage = %+v, want only the image the inventory could not resolve unchecked", got.Coverage)
	}
}

// A digest the inventory recorded without its platforms has them listed now,
// by digest, so a moved tag still cannot change them.
func TestAssessDigestsFromListsMissingPlatforms(t *testing.T) {
	prior := inventory(t)
	for i := range prior.Images {
		prior.Images[i].Platforms = nil
	}
	res := &fakeResolver{platforms: discoveredResolver().platforms}
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if !slices.Contains(res.listed, "nvcr.io/nvidia/gpu-operator@"+indexDigest) {
		t.Errorf("listed %v, want the operator's platforms listed by its inventory digest", res.listed)
	}
	op := imageByRef(t, got, "nvcr.io/nvidia/gpu-operator:v26.10.1")
	if want := discoveredResolver().platforms[indexDigest]; !reflect.DeepEqual(op.Platforms, want) {
		t.Errorf("operator platforms = %v, want %v", op.Platforms, want)
	}
}

// The earlier assessment is input from a file: a digest that does not parse
// refuses it, whether or not this recipe would reuse that digest.
func TestAssessDigestsFromInvalidDigest(t *testing.T) {
	prior := inventory(t)
	prior.Images = append(prior.Images, Image{Reference: "registry.example/gone:v1",
		Digest: "sha256:not-hex", DigestSource: DigestSourceRegistry})
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver(), WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if got != nil {
		t.Errorf("assessed %+v with an invalid reused digest", got)
	}
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `"sha256:not-hex"`)
}

// A node-provided image takes no platform list from the earlier assessment,
// even for a digest it recorded under another image, so a platform the node's
// copy cannot be checked for never makes coverage incomplete.
func TestAssessDigestsFromSkipsNodeProvided(t *testing.T) {
	prior := inventory(t)
	local := "registry.example/node-local@" + amdOnly
	never := []mirror.ImageUse{{Source: mirror.SourceManifest, ImageUse: bom.ImageUse{Kind: "DaemonSet", PullPolicy: "Never"}}}
	list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
		Component: "dra-driver", Type: "manifest", Images: []string{local},
		Uses: map[string][]mirror.ImageUse{local: never},
	}}}
	got, err := newTestAssessor(fakeDiscoverer{list: list}, &fakeResolver{}, WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if img := imageByRef(t, got, local); img.Platforms != nil || len(img.MissingPlatforms) != 0 {
		t.Errorf("node-provided image = %+v, want no platform list", img)
	}
	if !got.Coverage.Complete() || got.Coverage.NodeProvided != 1 {
		t.Errorf("coverage = %+v, want complete with one node-provided image", got.Coverage)
	}
}

// Only a digest the earlier assessment looked up in a registry is reused, so
// PriorResolvedAt is exactly when it was looked up. A digest that assessment
// itself reused, or took from a scan, has another lookup time, and is looked
// up again instead.
func TestAssessDigestsFromReusesOnlyRegistryLookups(t *testing.T) {
	const (
		op  = "nvcr.io/nvidia/gpu-operator:v26.10.1"
		amd = "registry.example/amd-only:v1"
	)
	prior := inventory(t)
	for i := range prior.Images {
		switch prior.Images[i].Reference {
		case op:
			prior.Images[i].DigestSource = DigestSourceAssessment
		case amd:
			prior.Images[i].DigestSource = DigestSourceScan
		}
	}
	res := discoveredResolver()
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, later(), WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	for _, ref := range []string{op, amd} {
		if img := imageByRef(t, got, ref); img.DigestSource != DigestSourceRegistry || !slices.Contains(res.resolved, ref) {
			t.Errorf("%s from %q, resolved %v; want it looked up again", ref, img.DigestSource, res.resolved)
		}
	}
	if !got.PriorResolvedAt.IsZero() {
		t.Errorf("priorResolvedAt = %v with no digest reused", got.PriorResolvedAt)
	}
}

// A reference that carries a digest keeps it, without a registry request,
// whatever digest the earlier assessment recorded for it, and takes that
// assessment's platform list for its own digest.
func TestAssessDigestsFromPinnedReference(t *testing.T) {
	pinned := "registry.example/shared@" + pinnedDigest
	prior := inventory(t)
	for i := range prior.Images {
		if prior.Images[i].Reference == pinned {
			prior.Images[i].Digest, prior.Images[i].DigestSource = amdOnly, DigestSourceRegistry
		}
	}
	prior.Images = append(prior.Images, Image{Reference: "registry.example/other@" + pinnedDigest,
		Digest: pinnedDigest, DigestSource: DigestSourceReference, Platforms: discoveredResolver().platforms[pinnedDigest]})
	res := discoveredResolver()
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, WithDigestsFrom(prior)).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	img := imageByRef(t, got, pinned)
	if img.Digest != pinnedDigest || img.DigestSource != DigestSourceReference || img.Platforms == nil {
		t.Errorf("pinned = %+v, want its own digest from the reference and the earlier platform list", img)
	}
	if slices.Contains(res.resolved, pinned) || len(res.listed) != 0 {
		t.Errorf("asked the registry about the pinned reference: resolved %v, listed %v", res.resolved, res.listed)
	}
}
