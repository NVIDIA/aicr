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
	stderrors "errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
)

const (
	pinnedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	indexDigest  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	amdOnly      = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	amdManifest  = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	armManifest  = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
)

type fakeDiscoverer struct {
	list *mirror.MirrorList
	err  error
}

func (f fakeDiscoverer) Discover(context.Context, *recipe.RecipeResult) (*mirror.MirrorList, error) {
	return f.list, f.err
}

type fakeResolver struct {
	mu        sync.Mutex
	digests   map[string]string
	platforms map[string][]oci.ImagePlatform
	resolved  []string
	listed    []string
}

func (f *fakeResolver) ResolveAll(_ context.Context, refs []string) []oci.ImageDigest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]oci.ImageDigest, 0, len(refs))
	for _, ref := range refs {
		f.resolved = append(f.resolved, ref)
		if _, pinned, ok := strings.Cut(ref, "@"); ok {
			out = append(out, oci.ImageDigest{Reference: ref, Digest: pinned})
			continue
		}
		if d, ok := f.digests[ref]; ok {
			out = append(out, oci.ImageDigest{Reference: ref, Digest: d})
			continue
		}
		out = append(out, oci.ImageDigest{Reference: ref,
			Err: errors.New(errors.ErrCodeUnauthorized, "resolve image "+ref+": status 401")})
	}
	return out
}

func (f *fakeResolver) Platforms(_ context.Context, ref string) ([]oci.ImagePlatform, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, ref)
	_, d, _ := strings.Cut(ref, "@")
	if p, ok := f.platforms[d]; ok {
		return p, nil
	}
	return nil, errors.New(errors.ErrCodeNotFound, "list platforms of "+ref)
}

// scheduling is the registry's node placement for the test components.
var scheduling = map[string]*recipe.ComponentConfig{
	"gpu-operator": {NodeScheduling: recipe.NodeSchedulingConfig{
		System:      recipe.SchedulingPaths{NodeSelectorPaths: []string{"operator.nodeSelector"}},
		Accelerated: recipe.SchedulingPaths{NodeSelectorPaths: []string{"daemonsets.nodeSelector"}},
	}},
	"cert-manager": {NodeScheduling: recipe.NodeSchedulingConfig{
		System: recipe.SchedulingPaths{NodeSelectorPaths: []string{"nodeSelector"}},
	}},
	"dra-driver": {NodeScheduling: recipe.NodeSchedulingConfig{
		Accelerated: recipe.SchedulingPaths{TolerationPaths: []string{"kubeletPlugin.tolerations"}},
	}},
	"crds-only": {},
}

func lookup(name string) *recipe.ComponentConfig { return scheduling[name] }

func gb300Recipe() *recipe.RecipeResult {
	return &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorGB300}}
}

func newTestAssessor(d Discoverer, r Resolver, opts ...Option) *Assessor {
	a := NewAssessor(d, r, append([]Option{WithClock(func() time.Time {
		return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	})}, opts...)...)
	a.componentConfig = func(*recipe.RecipeResult) (func(string) *recipe.ComponentConfig, error) { return lookup, nil }
	return a
}

func TestRequiredPlatforms(t *testing.T) {
	tests := []struct {
		name        string
		component   string
		accelerator recipe.CriteriaAcceleratorType
		override    []string
		want        []string
		wantProblem bool
	}{
		{name: "system only", component: "cert-manager", accelerator: recipe.CriteriaAcceleratorGB300,
			want: []string{"linux/amd64"}},
		{name: "accelerated only takes the accelerator's architecture", component: "dra-driver",
			accelerator: recipe.CriteriaAcceleratorGB300, want: []string{"linux/arm64"}},
		{name: "both pools need both", component: "gpu-operator", accelerator: recipe.CriteriaAcceleratorGB300,
			want: []string{"linux/amd64", "linux/arm64"}},
		{name: "no placement can land on either pool", component: "crds-only",
			accelerator: recipe.CriteriaAcceleratorGB300, want: []string{"linux/amd64", "linux/arm64"}},
		{name: "a component outside the registry can land on either pool", component: "external",
			accelerator: recipe.CriteriaAcceleratorGB300, want: []string{"linux/amd64", "linux/arm64"}},
		{name: "an x86 accelerator collapses both pools to one", component: "gpu-operator",
			accelerator: recipe.CriteriaAcceleratorH100, want: []string{"linux/amd64"}},
		{name: "accelerator any names no GPU architecture", component: "dra-driver",
			accelerator: recipe.CriteriaAcceleratorAny, wantProblem: true},
		{name: "override replaces the derived set", component: "dra-driver",
			accelerator: recipe.CriteriaAcceleratorAny, override: []string{"linux/arm64", "linux/amd64"},
			want: []string{"linux/amd64", "linux/arm64"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, problem := requiredPlatforms(tt.component, tt.accelerator, lookup, tt.override)
			if !reflect.DeepEqual(nonNil(got), nonNil(tt.want)) {
				t.Errorf("platforms = %v, want %v", got, tt.want)
			}
			if (problem != "") != tt.wantProblem {
				t.Errorf("problem = %q, want problem %v", problem, tt.wantProblem)
			}
		})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func discovered() *mirror.MirrorList {
	return &mirror.MirrorList{
		Components: []mirror.ComponentImages{
			{Component: "gpu-operator", Type: "helm", Images: []string{
				"nvcr.io/nvidia/gpu-operator:v26.10.1", "registry.example/shared@" + pinnedDigest}},
			{Component: "dra-driver", Type: "helm", Images: []string{
				"registry.example/amd-only:v1", "registry.example/shared@" + pinnedDigest}},
			{Component: "cert-manager", Type: "helm", Images: []string{"quay.io/jetstack/private:v1"}},
			{Component: "crds-only", Type: "helm"},
		},
	}
}

func discoveredResolver() *fakeResolver {
	return &fakeResolver{
		digests: map[string]string{
			"nvcr.io/nvidia/gpu-operator:v26.10.1": indexDigest,
			"registry.example/amd-only:v1":         amdOnly,
		},
		platforms: map[string][]oci.ImagePlatform{
			indexDigest:  {{Platform: "linux/amd64", Digest: amdManifest}, {Platform: "linux/arm64/v8", Digest: armManifest}},
			amdOnly:      {{Platform: "linux/amd64", Digest: amdOnly}},
			pinnedDigest: {{Platform: "linux/amd64", Digest: amdManifest}, {Platform: "linux/arm64", Digest: armManifest}},
		},
	}
}

func imageByRef(t *testing.T, a *Assessment, ref string) Image {
	t.Helper()
	for _, img := range a.Images {
		if img.Reference == ref {
			return img
		}
	}
	t.Fatalf("no image %s in %+v", ref, a.Images)
	return Image{}
}

func TestAssess(t *testing.T) {
	res := discoveredResolver()
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}

	if got.PlatformSource != PlatformSourceRecipe || got.Offline {
		t.Errorf("platform source = %q, offline = %v; want recipe, online", got.PlatformSource, got.Offline)
	}
	if want := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC); !got.ResolvedAt.Equal(want) {
		t.Errorf("resolvedAt = %v, want %v", got.ResolvedAt, want)
	}

	op := imageByRef(t, got, "nvcr.io/nvidia/gpu-operator:v26.10.1")
	if op.Digest != indexDigest || op.DigestSource != DigestSourceRegistry {
		t.Errorf("operator digest = %s from %q, want the looked-up index", op.Digest, op.DigestSource)
	}
	if want := []string{"linux/amd64", "linux/arm64"}; !reflect.DeepEqual(op.RequiredPlatforms, want) {
		t.Errorf("operator required = %v, want %v", op.RequiredPlatforms, want)
	}
	if len(op.MissingPlatforms) != 0 {
		t.Errorf("operator missing = %v; arm64/v8 satisfies arm64", op.MissingPlatforms)
	}

	shared := imageByRef(t, got, "registry.example/shared@"+pinnedDigest)
	if shared.DigestSource != DigestSourceReference {
		t.Errorf("shared digest source = %q, want reference", shared.DigestSource)
	}
	if want := []string{"dra-driver", "gpu-operator"}; !reflect.DeepEqual(shared.Components, want) {
		t.Errorf("shared components = %v, want %v", shared.Components, want)
	}

	amd := imageByRef(t, got, "registry.example/amd-only:v1")
	if want := []string{"linux/arm64"}; !reflect.DeepEqual(amd.MissingPlatforms, want) {
		t.Errorf("amd-only missing = %v, want %v: dra-driver runs on GB300 nodes", amd.MissingPlatforms, want)
	}

	private := imageByRef(t, got, "quay.io/jetstack/private:v1")
	if private.Digest != "" || len(private.Problems) == 0 || !strings.Contains(private.Problems[0], "401") {
		t.Errorf("private = %+v, want no digest and the lookup failure", private)
	}

	want := Coverage{Images: 4, Digests: 3, Unresolved: 1, MissingPlatforms: 1}
	counts := Coverage{Images: got.Coverage.Images, Digests: got.Coverage.Digests,
		Unresolved: got.Coverage.Unresolved, MissingPlatforms: got.Coverage.MissingPlatforms}
	if !reflect.DeepEqual(counts, want) {
		t.Errorf("coverage = %+v, want %+v", got.Coverage, want)
	}
	if got.Coverage.Complete() {
		t.Error("coverage complete despite an unresolved image and a missing platform")
	}
	if names := componentNames(got); !reflect.DeepEqual(names, []string{"gpu-operator", "dra-driver", "cert-manager", "crds-only"}) {
		t.Errorf("components = %v, want discovery order", names)
	}
	if slices.Contains(res.listed, "quay.io/jetstack/private:v1") {
		t.Error("listed platforms of an image with no digest")
	}
}

func componentNames(a *Assessment) []string {
	out := make([]string, 0, len(a.Components))
	for _, c := range a.Components {
		out = append(out, c.Name)
	}
	return out
}

// A CRD-only chart renders no images, which is complete; a chart that failed to
// render also lists none, which is not. The pilot's failed renders returned 4
// references and 16 warnings with a successful exit (#4599).
func TestAssessDiscoveryWarningsMakeCoverageIncomplete(t *testing.T) {
	clean := &mirror.MirrorList{Components: []mirror.ComponentImages{{Component: "crds-only", Type: "helm"}}}
	got, err := newTestAssessor(fakeDiscoverer{list: clean}, &fakeResolver{}).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if !got.Coverage.Complete() {
		t.Errorf("a component with no images and no warnings is incomplete: %+v", got.Coverage)
	}

	failed := &mirror.MirrorList{Components: []mirror.ComponentImages{
		{Component: "gpu-operator", Type: "helm", Warnings: []string{"helm template failed: cache miss"}},
		{Component: "crds-only", Type: "helm"},
	}}
	got, err = newTestAssessor(fakeDiscoverer{list: failed}, &fakeResolver{}).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if got.Coverage.Complete() {
		t.Error("coverage complete despite a failed render")
	}
	if want := []string{"gpu-operator"}; !reflect.DeepEqual(got.Coverage.IncompleteComponents, want) {
		t.Errorf("incomplete components = %v, want %v", got.Coverage.IncompleteComponents, want)
	}
	if p := got.Components[0].Problems; len(p) != 1 || !strings.Contains(p[0], "helm template failed") {
		t.Errorf("gpu-operator problems = %v, want the discovery warning", p)
	}
}

func TestAssessOffline(t *testing.T) {
	res := discoveredResolver()
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, res, WithOffline()).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if len(res.resolved)+len(res.listed) != 0 {
		t.Errorf("offline run asked the registry: resolved %v, listed %v", res.resolved, res.listed)
	}
	if !got.Offline || !got.ResolvedAt.IsZero() {
		t.Errorf("offline = %v, resolvedAt = %v; want offline with no lookup time", got.Offline, got.ResolvedAt)
	}
	if shared := imageByRef(t, got, "registry.example/shared@"+pinnedDigest); shared.Digest != pinnedDigest {
		t.Errorf("pinned digest lost offline: %+v", shared)
	}
	op := imageByRef(t, got, "nvcr.io/nvidia/gpu-operator:v26.10.1")
	if op.Digest != "" || len(op.Problems) == 0 || !strings.Contains(op.Problems[0], "offline") {
		t.Errorf("operator offline = %+v, want no digest and an offline problem", op)
	}
	if got.Coverage.UncheckedPlatforms != 4 || got.Coverage.Complete() {
		t.Errorf("coverage = %+v, want every image's platforms unchecked", got.Coverage)
	}
}

func TestAssessPlatformOverride(t *testing.T) {
	rec := &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorAny}}
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver(),
		WithPlatforms("linux/amd64")).Assess(context.Background(), rec)
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if got.PlatformSource != PlatformSourceOverride {
		t.Errorf("platform source = %q, want override", got.PlatformSource)
	}
	if amd := imageByRef(t, got, "registry.example/amd-only:v1"); len(amd.MissingPlatforms) != 0 {
		t.Errorf("amd-only missing = %v under an amd64-only override", amd.MissingPlatforms)
	}
	if len(got.Coverage.IncompleteComponents) != 0 {
		t.Errorf("incomplete components = %v; the override names every platform", got.Coverage.IncompleteComponents)
	}
}

func TestAssessUnknownGPUArchitecture(t *testing.T) {
	rec := &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorAny}}
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver()).Assess(context.Background(), rec)
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if !slices.Contains(got.Coverage.IncompleteComponents, "dra-driver") || got.Coverage.Complete() {
		t.Errorf("coverage = %+v, want dra-driver incomplete for want of a GPU architecture", got.Coverage)
	}
}

func TestAssessDiscoveryError(t *testing.T) {
	_, err := newTestAssessor(fakeDiscoverer{err: errors.New(errors.ErrCodeInvalidRequest, "bad descriptor")},
		&fakeResolver{}).Assess(context.Background(), gb300Recipe())
	if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
		t.Errorf("error = %v, want the discovery error's code", err)
	}
	if _, err = newTestAssessor(fakeDiscoverer{list: discovered()}, &fakeResolver{}).Assess(context.Background(), nil); err == nil {
		t.Error("a nil recipe was accepted")
	}
}

func TestAssessIsDeterministic(t *testing.T) {
	first, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver()).
		Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	for range 20 {
		again, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver()).
			Assess(context.Background(), gb300Recipe())
		if err != nil {
			t.Fatalf("Assess: %v", err)
		}
		if !reflect.DeepEqual(again, first) {
			t.Fatalf("output varied between runs:\n%+v\n%+v", first, again)
		}
	}
}

// An index whose only manifests are attestations publishes no platform: every
// required platform is missing, which is not the same as left unchecked.
func TestAssessImagePublishingNoPlatform(t *testing.T) {
	list := &mirror.MirrorList{Components: []mirror.ComponentImages{
		{Component: "cert-manager", Type: "helm", Images: []string{"registry.example/attestations-only:v1"}},
	}}
	res := &fakeResolver{digests: map[string]string{"registry.example/attestations-only:v1": amdOnly},
		platforms: map[string][]oci.ImagePlatform{amdOnly: nil}}
	got, err := newTestAssessor(fakeDiscoverer{list: list}, res).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	img := imageByRef(t, got, "registry.example/attestations-only:v1")
	if want := []string{"linux/amd64"}; !reflect.DeepEqual(img.MissingPlatforms, want) {
		t.Errorf("missing = %v, want %v", img.MissingPlatforms, want)
	}
	if got.Coverage.UncheckedPlatforms != 0 || got.Coverage.MissingPlatforms != 1 {
		t.Errorf("coverage = %+v, want the image counted missing, not unchecked", got.Coverage)
	}
}

// The default lookup reads the recipe's catalog, the embedded one here.
func TestRegistryConfigReadsTheCatalog(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	names := registry.Names()
	if len(names) == 0 {
		t.Fatal("embedded registry lists no components")
	}
	configFor, err := registryConfig(&recipe.RecipeResult{})
	if err != nil {
		t.Fatalf("registryConfig: %v", err)
	}
	if configFor(names[0]) == nil || configFor("not-a-component") != nil {
		t.Errorf("lookup of %q or of an unknown name disagrees with the registry", names[0])
	}
}

func scanSetup(t *testing.T) (*mirror.MirrorList, *fakeResolver, []*Scan) {
	t.Helper()
	list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
		Component: "gpu-operator", Type: "helm",
		Images: []string{kubectlRef, "registry.example/private:v1"},
		Uses: map[string][]mirror.ImageUse{
			kubectlRef: {{Source: mirror.SourceChart, ImageUse: bom.ImageUse{Kind: "Job", Name: "cleanup", Hook: "pre-delete"}}},
		},
	}}}
	res := &fakeResolver{
		digests:   map[string]string{kubectlRef: kubectlIndex},
		platforms: map[string][]oci.ImagePlatform{kubectlIndex: {{Platform: "linux/amd64", Digest: amdManifest}, {Platform: "linux/arm64", Digest: kubectlArm64}}},
	}
	byReference := &Scan{Name: "private.json", Scanner: "grype", Reference: "registry.example/private:v1",
		RepoDigests: []string{"registry.example/private@" + amdOnly}, Platform: "linux/amd64"}
	unmatched := &Scan{Name: "other.json", Scanner: "grype", Reference: "registry.example/other:v9",
		ManifestDigest: pinnedDigest, Platform: "linux/amd64", Findings: []Finding{{ID: "CVE-1", Package: Package{Name: "x"}}}}
	return list, res, []*Scan{readFixture(t, kubectlFixture), byReference, unmatched}
}

func TestAssessMatchesScans(t *testing.T) {
	list, res, scans := scanSetup(t)
	got, err := newTestAssessor(fakeDiscoverer{list: list}, res, WithScans(scans...)).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}

	kubectl := imageByRef(t, got, kubectlRef)
	if len(kubectl.Scans) != 1 || kubectl.Scans[0].MatchedBy != MatchedByDigest || kubectl.Scans[0].Platform != "linux/arm64" {
		t.Errorf("kubectl scans = %+v, want the arm64 scan matched by digest", kubectl.Scans)
	}
	if want := []string{"linux/amd64"}; !reflect.DeepEqual(kubectl.UnscannedPlatforms, want) {
		t.Errorf("kubectl unscanned = %v, want %v", kubectl.UnscannedPlatforms, want)
	}
	if want := []Use{{Component: "gpu-operator", Source: mirror.SourceChart, Kind: "Job", Name: "cleanup", Hook: "pre-delete"}}; !reflect.DeepEqual(kubectl.Uses, want) {
		t.Errorf("kubectl uses = %+v, want %+v", kubectl.Uses, want)
	}

	private := imageByRef(t, got, "registry.example/private:v1")
	if private.Digest != amdOnly || private.DigestSource != DigestSourceScan {
		t.Errorf("private digest = %s from %q, want the scan's, observed at scan time", private.Digest, private.DigestSource)
	}
	if len(private.Scans) != 1 || private.Scans[0].MatchedBy != MatchedByReference {
		t.Errorf("private scans = %+v, want one matched by reference", private.Scans)
	}
	if want := []string{"linux/arm64"}; !reflect.DeepEqual(private.UnscannedPlatforms, want) {
		t.Errorf("private unscanned = %v, want %v", private.UnscannedPlatforms, want)
	}

	if len(got.UnmatchedScans) != 1 || got.UnmatchedScans[0].Name != "other.json" || got.UnmatchedScans[0].Findings != nil {
		t.Errorf("unmatched = %+v, want other.json without its findings", got.UnmatchedScans)
	}
	c := got.Coverage
	if c.Scans != 3 || c.UnmatchedScans != 1 || c.UnscannedPlatforms != 2 || c.Complete() {
		t.Errorf("coverage = %+v, want 3 scans, 1 unmatched, 2 unscanned platforms, incomplete", c)
	}
}

// A scan that records only the platform manifest it read, not the index,
// still matches through the index's platform list.
func TestAssessMatchesScanByPlatformManifest(t *testing.T) {
	list, res, _ := scanSetup(t)
	scan := &Scan{Name: "arm.json", Scanner: "grype", ManifestDigest: kubectlArm64, Platform: "linux/arm64"}
	got, err := newTestAssessor(fakeDiscoverer{list: list}, res, WithScans(scan)).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if kubectl := imageByRef(t, got, kubectlRef); len(kubectl.Scans) != 1 || kubectl.Scans[0].MatchedBy != MatchedByDigest {
		t.Errorf("kubectl scans = %+v, want the arm64 manifest matched by digest", kubectl.Scans)
	}
}

// Without scan input the assessment is an inventory: nothing is counted as
// unscanned.
func TestAssessWithoutScans(t *testing.T) {
	list, res, _ := scanSetup(t)
	got, err := newTestAssessor(fakeDiscoverer{list: list}, res).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if got.Coverage.UnscannedPlatforms != 0 || imageByRef(t, got, kubectlRef).UnscannedPlatforms != nil {
		t.Errorf("unscanned counted without scan input: %+v", got.Coverage)
	}
}

func TestAssessmentHeader(t *testing.T) {
	got, err := newTestAssessor(fakeDiscoverer{list: discovered()}, discoveredResolver()).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if got.APIVersion != APIVersion || got.Kind != Kind {
		t.Errorf("header = %s %s, want %s %s", got.APIVersion, got.Kind, APIVersion, Kind)
	}
}

// A scan attached through the index digest covers only the platform whose
// manifest it records; its platform label alone proves nothing.
func TestAssessScanCoversOnlyTheManifestItRead(t *testing.T) {
	tests := []struct {
		name          string
		scan          *Scan
		wantUnscanned []string
		wantProblem   string
	}{
		{
			name: "label and manifest agree",
			scan: &Scan{Name: "arm.json", Scanner: "grype", RepoDigests: []string{kubectlRepoDigs},
				ManifestDigest: kubectlArm64, Platform: "linux/arm64"},
			wantUnscanned: []string{"linux/amd64"},
		},
		{
			name: "manifest is not one of the index's",
			scan: &Scan{Name: "other.json", Scanner: "grype", RepoDigests: []string{kubectlRepoDigs},
				ManifestDigest: pinnedDigest, Platform: "linux/arm64"},
			wantUnscanned: []string{"linux/amd64", "linux/arm64"},
			wantProblem:   "is not a platform manifest",
		},
		{
			name: "label disagrees with the manifest",
			scan: &Scan{Name: "mislabeled.json", Scanner: "grype", RepoDigests: []string{kubectlRepoDigs},
				ManifestDigest: amdManifest, Platform: "linux/arm64"},
			wantUnscanned: []string{"linux/arm64"},
			wantProblem:   "labels its platform linux/arm64",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list, res, _ := scanSetup(t)
			got, err := newTestAssessor(fakeDiscoverer{list: list}, res, WithScans(tt.scan)).
				Assess(context.Background(), gb300Recipe())
			if err != nil {
				t.Fatalf("Assess: %v", err)
			}
			kubectl := imageByRef(t, got, kubectlRef)
			if !reflect.DeepEqual(kubectl.UnscannedPlatforms, tt.wantUnscanned) {
				t.Errorf("unscanned = %v, want %v", kubectl.UnscannedPlatforms, tt.wantUnscanned)
			}
			problems := strings.Join(kubectl.Problems, " | ")
			if (tt.wantProblem == "") != (problems == "") || !strings.Contains(problems, tt.wantProblem) {
				t.Errorf("problems = %q, want one containing %q", problems, tt.wantProblem)
			}
		})
	}
}

// A threshold lists findings at or above it, keeps every severity in the
// counts, and keeps a finding whose severity the scanner could not rate.
func TestAssessMinSeverity(t *testing.T) {
	list, res, _ := scanSetup(t)
	scan := &Scan{Name: "arm.json", Scanner: "grype", RepoDigests: []string{kubectlRepoDigs},
		ManifestDigest: kubectlArm64, Platform: "linux/arm64",
		Counts: map[string]int{"Critical": 1, "High": 1, "Medium": 1, "Low": 1},
		Findings: []Finding{
			{ID: "CVE-C", Severity: "Critical", Package: Package{Name: "a"}},
			{ID: "CVE-H", Severity: "High", Package: Package{Name: "a"}},
			{ID: "CVE-M", Severity: "Medium", Package: Package{Name: "a"}},
			{ID: "CVE-L", Severity: "Low", Package: Package{Name: "a"}},
			{ID: "CVE-U", Severity: "Unknown", Package: Package{Name: "a"}},
		}}
	tests := []struct {
		name string
		opts []Option
		want []string
	}{
		{"no threshold lists every finding", nil, []string{"CVE-C", "CVE-H", "CVE-M", "CVE-L", "CVE-U"}},
		{"high", []Option{WithMinSeverity("high")}, []string{"CVE-C", "CVE-H", "CVE-U"}},
		{"case is ignored", []Option{WithMinSeverity("Critical")}, []string{"CVE-C", "CVE-U"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := append([]Option{WithScans(scan)}, tt.opts...)
			got, err := newTestAssessor(fakeDiscoverer{list: list}, res, opts...).Assess(context.Background(), gb300Recipe())
			if err != nil {
				t.Fatalf("Assess: %v", err)
			}
			kubectl := imageByRef(t, got, kubectlRef)
			ids := make([]string, 0, len(kubectl.Scans[0].Findings))
			for _, f := range kubectl.Scans[0].Findings {
				ids = append(ids, f.ID)
			}
			if !reflect.DeepEqual(ids, tt.want) {
				t.Errorf("findings = %v, want %v", ids, tt.want)
			}
			if kubectl.Scans[0].Counts["Low"] != 1 {
				t.Errorf("counts = %v, want every severity kept", kubectl.Scans[0].Counts)
			}
			if len(scan.Findings) != 5 {
				t.Fatalf("the caller's scan lost findings: %d", len(scan.Findings))
			}
		})
	}
}

func TestParseSeverity(t *testing.T) {
	for _, tt := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"high", "High", false}, {"MEDIUM", "Medium", false}, {"negligible", "Negligible", false},
		{"", "", false}, {"severe", "", true}, {"unknown", "", true},
	} {
		got, err := ParseSeverity(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseSeverity(%q) = %q, %v; want %q, error %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

// An image every use runs with imagePullPolicy Never is preloaded on the
// node: no registry has it, so it is reported as node-provided instead of
// unresolved, and the registry is not asked about it (#4651). One use that
// may pull is enough to need a digest.
func TestAssessNodeProvidedImage(t *testing.T) {
	const local = "cos-nvidia-installer:fixed"
	never := mirror.ImageUse{Source: mirror.SourceManifest,
		ImageUse: bom.ImageUse{Kind: "DaemonSet", Name: "nvidia-driver-installer", PullPolicy: "Never"}}
	pulled := mirror.ImageUse{Source: mirror.SourceManifest,
		ImageUse: bom.ImageUse{Kind: "DaemonSet", Name: "nvidia-driver-installer"}}
	tests := []struct {
		name         string
		uses         []mirror.ImageUse
		opts         []Option
		nodeProvided bool
	}{
		{"every use Never", []mirror.ImageUse{never}, nil, true},
		{"every use Never, offline", []mirror.ImageUse{never}, []Option{WithOffline()}, true},
		{"every use Never, with scans", []mirror.ImageUse{never}, []Option{WithScans()}, true},
		{"one use may pull", []mirror.ImageUse{never, pulled}, nil, false},
		{"no recorded use", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
				Component: "gcp-driver-installer", Type: "manifest", Images: []string{local},
				Uses: map[string][]mirror.ImageUse{local: tt.uses},
			}}}
			res := &fakeResolver{}
			got, err := newTestAssessor(fakeDiscoverer{list: list}, res, tt.opts...).Assess(context.Background(), gb300Recipe())
			if err != nil {
				t.Fatalf("Assess: %v", err)
			}
			img := imageByRef(t, got, local)
			if img.NodeProvided != tt.nodeProvided {
				t.Fatalf("nodeProvided = %v, want %v: %+v", img.NodeProvided, tt.nodeProvided, img)
			}
			if !tt.nodeProvided {
				if got.Coverage.NodeProvided != 0 || got.Coverage.Complete() {
					t.Errorf("coverage = %+v, want the image to need a digest", got.Coverage)
				}
				return
			}
			if slices.Contains(res.resolved, local) || len(img.Problems) != 0 || img.Digest != "" {
				t.Errorf("node-provided image looked up or flagged: resolved %v, image %+v", res.resolved, img)
			}
			if img.Uses[0].PullPolicy != "Never" {
				t.Errorf("uses = %+v, want the pull policy recorded", img.Uses)
			}
			want := Coverage{Images: 1, NodeProvided: 1}
			if !reflect.DeepEqual(got.Coverage, want) || !got.Coverage.Complete() {
				t.Errorf("coverage = %+v, want %+v and complete", got.Coverage, want)
			}
		})
	}
}

// Skipping a node-provided image keeps every other image's lookup result,
// and its digest source, with the image it belongs to.
func TestAssessNodeProvidedBesideRegistryImages(t *testing.T) {
	const (
		local  = "cos-nvidia-installer:fixed"
		tagged = "nvcr.io/nvidia/gpu-operator:v26.10.1"
		pinned = "registry.example/shared@" + pinnedDigest
	)
	never := []mirror.ImageUse{{Source: mirror.SourceManifest, ImageUse: bom.ImageUse{Kind: "DaemonSet", PullPolicy: "Never"}}}
	list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
		Component: "gpu-operator", Type: "helm", Images: []string{local, tagged, pinned},
		Uses: map[string][]mirror.ImageUse{local: never},
	}}}
	res := &fakeResolver{digests: map[string]string{tagged: indexDigest}}
	got, err := newTestAssessor(fakeDiscoverer{list: list}, res).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if want := []string{tagged, pinned}; !reflect.DeepEqual(res.resolved, want) {
		t.Errorf("resolved %v, want %v", res.resolved, want)
	}
	if img := imageByRef(t, got, tagged); img.Digest != indexDigest || img.DigestSource != DigestSourceRegistry {
		t.Errorf("%s = %s from %q, want %s from the registry", tagged, img.Digest, img.DigestSource, indexDigest)
	}
	if img := imageByRef(t, got, pinned); img.Digest != pinnedDigest || img.DigestSource != DigestSourceReference {
		t.Errorf("%s = %s from %q, want its own digest from the reference", pinned, img.Digest, img.DigestSource)
	}
}

// A node-provided image whose reference carries a digest keeps it without a
// registry request, so a scan of that digest under another name still matches.
func TestAssessNodeProvidedKeepsReferenceDigest(t *testing.T) {
	pinned := "registry.example/tool@" + pinnedDigest
	never := []mirror.ImageUse{{Source: mirror.SourceManifest, ImageUse: bom.ImageUse{Kind: "DaemonSet", PullPolicy: "Never"}}}
	scan := &Scan{Name: "tool.json", Scanner: "grype", Reference: "mirror.example/tool@" + pinnedDigest,
		ManifestDigest: pinnedDigest, Platform: "linux/amd64"}
	for _, offline := range []bool{false, true} {
		opts := []Option{WithScans(scan)}
		if offline {
			opts = append(opts, WithOffline())
		}
		list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
			Component: "driver-installer", Type: "manifest", Images: []string{pinned},
			Uses: map[string][]mirror.ImageUse{pinned: never},
		}}}
		res := &fakeResolver{}
		got, err := newTestAssessor(fakeDiscoverer{list: list}, res, opts...).Assess(context.Background(), gb300Recipe())
		if err != nil {
			t.Fatalf("offline=%v Assess: %v", offline, err)
		}
		img := imageByRef(t, got, pinned)
		if !img.NodeProvided || img.Digest != pinnedDigest || img.DigestSource != DigestSourceReference {
			t.Errorf("offline=%v image = %+v, want node-provided with its reference digest", offline, img)
		}
		if len(img.Scans) != 1 || img.Scans[0].MatchedBy != MatchedByDigest || len(got.UnmatchedScans) != 0 {
			t.Errorf("offline=%v scans %+v, unmatched %+v; want the scan matched by digest", offline, img.Scans, got.UnmatchedScans)
		}
		if len(res.resolved)+len(res.listed) != 0 {
			t.Errorf("offline=%v asked the registry: resolved %v, listed %v", offline, res.resolved, res.listed)
		}
	}
}

// A node-provided image without a digest takes neither a scan of its reference
// nor that scan's digest (#4662).
func TestAssessNodeProvidedIgnoresScanOfItsReference(t *testing.T) {
	const local = "cos-nvidia-installer:fixed"
	never := []mirror.ImageUse{{Source: mirror.SourceManifest, ImageUse: bom.ImageUse{Kind: "DaemonSet", PullPolicy: "Never"}}}
	list := &mirror.MirrorList{Components: []mirror.ComponentImages{{
		Component: "driver-installer", Type: "manifest", Images: []string{local},
		Uses: map[string][]mirror.ImageUse{local: never},
	}}}
	scan := &Scan{Name: "local.json", Reference: local, ManifestDigest: pinnedDigest}
	got, err := newTestAssessor(fakeDiscoverer{list: list}, &fakeResolver{}, WithScans(scan)).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	img := imageByRef(t, got, local)
	if !img.NodeProvided || img.Digest != "" || len(img.Scans) != 0 {
		t.Errorf("image = %+v, want node-provided without a digest or scan", img)
	}
	if len(got.UnmatchedScans) != 1 || got.UnmatchedScans[0].Name != scan.Name {
		t.Errorf("unmatched = %+v, want %s", got.UnmatchedScans, scan.Name)
	}
}
