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

package bundler

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/opencontainers/go-digest"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/yamlalias/yamlaliastest"
	"aicr.run/recipes"
)

var _ imageDigestResolver = (*oci.ImageResolver)(nil)

const (
	planTestBlocker = "https://github.com/example/operator/issues/1"
	planTestApp     = "registry.example.com/example/app:v2.0.0"
	planTestSidecar = "registry.example.com/example/sidecar:v3.0.0"
)

// fakeDigestResolver records every call and answers each reference with, in
// this order, the context error once ctx has ended, the error errs holds for
// it, the digest digests holds for it, or the digest of its own text. during
// runs inside each call, before any answer. A non-nil results is returned as
// is.
type fakeDigestResolver struct {
	errs    map[string]error
	digests map[string]string
	results []oci.ImageDigest
	during  func()
	calls   [][]string
}

func (f *fakeDigestResolver) ResolveAll(ctx context.Context, refs []string) []oci.ImageDigest {
	f.calls = append(f.calls, slices.Clone(refs))
	if f.during != nil {
		f.during()
	}
	if f.results != nil {
		return f.results
	}
	out := make([]oci.ImageDigest, len(refs))
	for i, ref := range refs {
		out[i].Reference = ref
		switch {
		case ctx.Err() != nil:
			out[i].Err = errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "resolve image "+ref)
		case f.errs[ref] != nil:
			out[i].Err = f.errs[ref]
		case f.digests[ref] != "":
			out[i].Digest = f.digests[ref]
		default:
			out[i].Digest = planTestDigestOf(ref)
		}
	}
	return out
}

func planTestDigestOf(ref string) string { return digest.FromString(ref).String() }

// planRender returns a Pod manifest with one container per image.
func planRender(images ...string) []byte {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n  name: planned\nspec:\n  containers:\n")
	for i, img := range images {
		fmt.Fprintf(&b, "    - name: c%d\n      image: %q\n", i, img)
	}
	return []byte(b.String())
}

func planItem(image string, pins ...*bom.ImagePin) bom.PinnableImage {
	if len(pins) == 0 {
		pins = []*bom.ImagePin{{Reference: pinPath(strings.ReplaceAll(path.Base(image), ":", "-") + ".image")}}
	}
	return bom.PinnableImage{Image: image, Pins: pins}
}

func planBlocked(image string) bom.PinnableImage {
	return bom.PinnableImage{Image: image, BlockedBy: pinPath(planTestBlocker)}
}

// planGated returns item behind the gate <name>.enabled.
func planGated(name string, item bom.PinnableImage) bom.PinnableImage {
	item.EnabledBy = pinPath(name + ".enabled")
	return item
}

// planGates returns values that set a.enabled and b.enabled.
func planGates(a, b bool) map[string]any {
	return map[string]any{"a": map[string]any{"enabled": a}, "b": map[string]any{"enabled": b}}
}

// wantUnpinned is an unpinned image a test expects, with a substring its
// reason must hold and, when code is set, the code its Err must report.
type wantUnpinned struct {
	ref    string
	kind   unpinnedKind
	reason string
	code   errors.ErrorCode
}

func TestPlanImagePins(t *testing.T) {
	lookupErr := errors.New(errors.ErrCodeNotFound, "resolve image "+planTestApp+": manifest unknown")
	tests := []struct {
		name         string
		items        []bom.PinnableImage
		values       map[string]any
		render       []byte
		errs         map[string]error
		digests      map[string]string
		results      []oci.ImageDigest
		wantPins     []string
		wantUnpinned []wantUnpinned
		wantCalls    [][]string
	}{
		{
			name:  "an image rendered by digest needs nothing",
			items: []bom.PinnableImage{planItem(pinTestImage)},
			render: planRender(pinTestImage+"@"+pinTestDigest, pinTestRepo+"@"+pinTestOther,
				"registry.example.com/example/unlisted@"+pinTestDigest),
		},
		{
			name:   "an item with no tag matches no rendered image",
			items:  []bom.PinnableImage{planItem("registry.example.com/example/app")},
			render: planRender("registry.example.com/example/app:latest"),
			wantUnpinned: []wantUnpinned{{ref: "registry.example.com/example/app:latest", kind: unpinnedNotListed,
				reason: "names no item"}},
		},
		{
			name:      "a bare name with no tag and no registry host is pinned by its item at latest",
			items:     []bom.PinnableImage{planItem("busybox:latest")},
			render:    planRender("busybox"),
			wantPins:  []string{"busybox:latest"},
			wantCalls: [][]string{{"busybox:latest"}},
		},
		{
			name:  "a driver descriptor is in neither list",
			items: []bom.PinnableImage{planItem("nvcr.io/nvidia/driver:570.86.16")},
			render: []byte("apiVersion: nvidia.com/v1\nkind: ClusterPolicy\nmetadata:\n  name: cp\nspec:\n" +
				"  driver:\n    repository: nvcr.io/nvidia\n    image: driver\n    version: \"570.86.16\"\n"),
		},
		{
			name:  "an empty render gives an empty plan",
			items: []bom.PinnableImage{planItem(pinTestImage)},
		},
		{
			name:    "a lookup that returns an empty digest and no error leaves the image unpinned",
			items:   []bom.PinnableImage{planItem(planTestApp)},
			render:  planRender(planTestApp),
			results: []oci.ImageDigest{{Reference: planTestApp}},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "not a digest AICR accepts", code: errors.ErrCodeInternal}},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name:      "a listed image with pins rendered by tag is pinned",
			items:     []bom.PinnableImage{planItem(pinTestImage)},
			render:    planRender(pinTestImage),
			wantPins:  []string{pinTestImage},
			wantCalls: [][]string{{pinTestImage}},
		},
		{
			name:   "a lookup that times out on its own leaves the image unpinned",
			items:  []bom.PinnableImage{planItem(planTestApp)},
			render: planRender(planTestApp),
			errs: map[string]error{planTestApp: errors.New(errors.ErrCodeTimeout,
				"resolve image "+planTestApp+": lookup timed out")},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "lookup timed out"}},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name:   "a result with both an error and a digest leaves the image unpinned",
			items:  []bom.PinnableImage{planItem(planTestApp)},
			render: planRender(planTestApp),
			results: []oci.ImageDigest{{Reference: planTestApp, Digest: planTestDigestOf(planTestApp),
				Err: lookupErr}},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "manifest unknown"}},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name:   "a failed lookup leaves the image unpinned",
			items:  []bom.PinnableImage{planItem(planTestApp)},
			render: planRender(planTestApp),
			errs:   map[string]error{planTestApp: lookupErr},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "manifest unknown"}},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name:      "a lookup that returns a sha512 digest is pinned",
			items:     []bom.PinnableImage{planItem(planTestApp)},
			render:    planRender(planTestApp),
			digests:   map[string]string{planTestApp: digest.SHA512.FromString(planTestApp).String()},
			wantPins:  []string{planTestApp},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name: "a sha512 digest is pinned by the item that can hold it and not by those with a sha256Hex pin",
			items: []bom.PinnableImage{
				planGated("a", planItem(planTestApp, &bom.ImagePin{SHA256Hex: pinPath("app.sha")})),
				planItem(planTestApp),
				planGated("b", planItem(planTestApp, &bom.ImagePin{SHA256Hex: pinPath("sidecar.sha")})),
			},
			values:   planGates(true, true),
			render:   planRender(planTestApp),
			digests:  map[string]string{planTestApp: digest.SHA512.FromString(planTestApp).String()},
			wantPins: []string{planTestApp},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: `path "app.sha" takes the hex of a sha256 digest`, code: errors.ErrCodeInvalidRequest}},
			wantCalls: [][]string{{planTestApp, planTestApp, planTestApp}},
		},
		{
			name:   "a failed lookup reports the image as the render spells it",
			items:  []bom.PinnableImage{planItem("docker.io/library/busybox:1.36")},
			render: planRender("busybox:1.36"),
			errs:   map[string]error{"docker.io/library/busybox:1.36": lookupErr},
			wantUnpinned: []wantUnpinned{{ref: "busybox:1.36", kind: unpinnedLookupFailed,
				reason: "manifest unknown"}},
			wantCalls: [][]string{{"docker.io/library/busybox:1.36"}},
		},
		{
			name:   "a blocked image is not looked up",
			items:  []bom.PinnableImage{planBlocked(planTestApp)},
			render: planRender(planTestApp),
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedBlockedUpstream,
				reason: planTestBlocker}},
		},
		{
			name:   "an image no item names is not listed",
			items:  []bom.PinnableImage{planItem(pinTestImage)},
			render: planRender(planTestApp),
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedNotListed,
				reason: "names no item"}},
		},
		{
			name: "a repository listed only at other tags is not listed",
			items: []bom.PinnableImage{
				planItem("registry.example.com/example/app:v1.1.0"), planItem("registry.example.com/example/app:v1.0.0"),
			},
			render: planRender(planTestApp),
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedNotListed,
				reason: "only at v1.0.0, v1.1.0, not at v2.0.0"}},
		},
		{
			name:   "a string that is not a valid image reference is unpinned",
			items:  []bom.PinnableImage{planItem(pinTestImage)},
			render: planRender("registry.example.com/Example/App:v1"),
			wantUnpinned: []wantUnpinned{{ref: "registry.example.com/Example/App:v1", kind: unpinnedInvalidReference,
				reason: "not a valid image reference: invalid reference format: repository name (Example/App) must be lowercase"}},
		},
		{
			name:   "a listed image the render does not show is ignored",
			items:  []bom.PinnableImage{planItem(pinTestImage), planBlocked(planTestSidecar)},
			render: planRender("registry.example.com/example/other@" + pinTestDigest),
		},
		{
			name: "a listed image the render does not show is not looked up",
			items: []bom.PinnableImage{
				planItem(planTestApp), planItem(pinTestImage), planBlocked(planTestSidecar),
			},
			render:    planRender(pinTestImage),
			wantPins:  []string{pinTestImage},
			wantCalls: [][]string{{pinTestImage}},
		},
		{
			name:      "one image spelled two ways is looked up and pinned once",
			items:     []bom.PinnableImage{planItem("busybox:1.36")},
			render:    planRender("busybox:1.36", "docker.io/library/busybox:1.36"),
			wantPins:  []string{"busybox:1.36"},
			wantCalls: [][]string{{"busybox:1.36"}},
		},
		{
			name:      "an item spelled in full matches the short spelling the render shows",
			items:     []bom.PinnableImage{planItem("docker.io/library/busybox:1.36")},
			render:    planRender("busybox:1.36"),
			wantPins:  []string{"docker.io/library/busybox:1.36"},
			wantCalls: [][]string{{"docker.io/library/busybox:1.36"}},
		},
		{
			name:      "a short item spelling matches the full spelling the render shows",
			items:     []bom.PinnableImage{planItem("busybox:1.36")},
			render:    planRender("docker.io/library/busybox:1.36"),
			wantPins:  []string{"busybox:1.36"},
			wantCalls: [][]string{{"busybox:1.36"}},
		},
		{
			name:   "a nil list leaves every image rendered by tag not listed",
			items:  nil,
			render: planRender(planTestSidecar, planTestApp, pinTestRepo+"@"+pinTestDigest),
			wantUnpinned: []wantUnpinned{
				{ref: planTestApp, kind: unpinnedNotListed, reason: "names no item"},
				{ref: planTestSidecar, kind: unpinnedNotListed, reason: "names no item"},
			},
		},
		{
			name:   "an empty list leaves every image rendered by tag not listed",
			items:  []bom.PinnableImage{},
			render: planRender(planTestSidecar, planTestApp),
			wantUnpinned: []wantUnpinned{
				{ref: planTestApp, kind: unpinnedNotListed, reason: "names no item"},
				{ref: planTestSidecar, kind: unpinnedNotListed, reason: "names no item"},
			},
		},
		{
			name:   "a render with no images gives an empty plan",
			items:  []bom.PinnableImage{planItem(pinTestImage)},
			render: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: empty\ndata:\n  key: value\n"),
		},
		{
			name: "a failed lookup in the middle keeps the other pins in list order",
			items: []bom.PinnableImage{
				planItem(planTestSidecar), planItem(planTestApp), planItem(pinTestImage),
			},
			render:   planRender(pinTestImage, planTestApp, planTestSidecar),
			errs:     map[string]error{planTestApp: lookupErr},
			wantPins: []string{planTestSidecar, pinTestImage},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "manifest unknown"}},
			wantCalls: [][]string{{planTestSidecar, planTestApp, pinTestImage}},
		},
		{
			name: "pins follow the list and unpinned images are sorted by reference",
			items: []bom.PinnableImage{
				planItem("registry.example.com/z/last:v1"),
				planBlocked("registry.example.com/b/blocked:v1"),
				planItem("registry.example.com/a/first:v1"),
				planItem("registry.example.com/m/middle:v1"),
			},
			render: planRender("registry.example.com/a/first:v1", "registry.example.com/m/middle:v1",
				"registry.example.com/z/last:v1", "registry.example.com/y/unlisted:v1",
				"registry.example.com/b/blocked:v1", "registry.example.com/c/unlisted:v1"),
			wantPins: []string{
				"registry.example.com/z/last:v1", "registry.example.com/a/first:v1",
				"registry.example.com/m/middle:v1",
			},
			wantUnpinned: []wantUnpinned{
				{ref: "registry.example.com/b/blocked:v1", kind: unpinnedBlockedUpstream, reason: planTestBlocker},
				{ref: "registry.example.com/c/unlisted:v1", kind: unpinnedNotListed, reason: "names no item"},
				{ref: "registry.example.com/y/unlisted:v1", kind: unpinnedNotListed, reason: "names no item"},
			},
			wantCalls: [][]string{{
				"registry.example.com/z/last:v1", "registry.example.com/a/first:v1",
				"registry.example.com/m/middle:v1",
			}},
		},
		{
			name:      "an item whose gate is off is not used",
			items:     []bom.PinnableImage{planGated("a", planItem(planTestApp)), planGated("b", planBlocked(planTestApp))},
			values:    planGates(true, false),
			render:    planRender(planTestApp),
			wantPins:  []string{planTestApp},
			wantCalls: [][]string{{planTestApp}},
		},
		{
			name:   "an image whose items all have their gate off is not listed",
			items:  []bom.PinnableImage{planGated("a", planItem(planTestApp)), planGated("b", planItem(planTestApp))},
			values: planGates(false, false),
			render: planRender(planTestApp),
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedNotListed,
				reason: "only with enabledBy a.enabled, b.enabled, which the values do not turn on"}},
		},
		{
			name:         "an image with a pinned and a blocked item is pinned and unpinned",
			items:        []bom.PinnableImage{planItem(planTestApp), planGated("a", planBlocked(planTestApp))},
			values:       planGates(true, false),
			render:       planRender(planTestApp),
			wantPins:     []string{planTestApp},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedBlockedUpstream, reason: planTestBlocker}},
			wantCalls:    [][]string{{planTestApp}},
		},
		{
			name: "an image is unpinned once for each upstream issue",
			items: []bom.PinnableImage{
				planBlocked(planTestApp), planGated("a", planBlocked(planTestApp)),
				planGated("b", bom.PinnableImage{Image: planTestApp, BlockedBy: pinPath(planTestBlocker + "2")}),
			},
			values: planGates(true, true),
			render: planRender(planTestApp),
			wantUnpinned: []wantUnpinned{
				{ref: planTestApp, kind: unpinnedBlockedUpstream, reason: planTestBlocker},
				{ref: planTestApp, kind: unpinnedBlockedUpstream, reason: planTestBlocker + "2"},
			},
		},
		{
			name:   "a failed lookup of an image with two items is reported once",
			items:  []bom.PinnableImage{planItem(planTestApp), planGated("a", planItem(planTestApp))},
			values: planGates(true, false),
			render: planRender(planTestApp),
			errs:   map[string]error{planTestApp: lookupErr},
			wantUnpinned: []wantUnpinned{{ref: planTestApp, kind: unpinnedLookupFailed,
				reason: "manifest unknown"}},
			wantCalls: [][]string{{planTestApp, planTestApp}},
		},
		{
			name:      "a gate that is not a bool is not read for an image the render does not show",
			items:     []bom.PinnableImage{planGated("a", planItem(planTestSidecar)), planItem(planTestApp)},
			values:    map[string]any{"a": map[string]any{"enabled": "yes"}},
			render:    planRender(planTestApp),
			wantPins:  []string{planTestApp},
			wantCalls: [][]string{{planTestApp}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := &fakeDigestResolver{errs: tt.errs, digests: tt.digests, results: tt.results}
			plan, err := planImagePins(context.Background(), "example", tt.items, tt.values, tt.render, resolver)
			if err != nil {
				t.Fatalf("planImagePins() error = %v", err)
			}
			var gotPins []string
			for _, p := range plan.Pins {
				gotPins = append(gotPins, p.Item.Image)
				if want := cmp.Or(tt.digests[p.Item.Image], planTestDigestOf(p.Item.Image)); p.Digest != want {
					t.Errorf("pin %q digest = %s, want %s", p.Item.Image, p.Digest, want)
				}
			}
			if !slices.Equal(gotPins, tt.wantPins) {
				t.Errorf("pins = %q, want %q", gotPins, tt.wantPins)
			}
			if len(plan.Unpinned) != len(tt.wantUnpinned) {
				t.Fatalf("unpinned = %+v, want %+v", plan.Unpinned, tt.wantUnpinned)
			}
			for i, want := range tt.wantUnpinned {
				got := plan.Unpinned[i]
				if got.Reference != want.ref || got.Kind != want.kind || !strings.Contains(got.Reason, want.reason) {
					t.Errorf("unpinned[%d] = %+v, want %+v", i, got, want)
				}
				if (got.BlockedBy != "") != (want.kind == unpinnedBlockedUpstream) {
					t.Errorf("unpinned[%d] BlockedBy = %q for kind %s", i, got.BlockedBy, got.Kind)
				}
				if (got.Err != nil) != (want.kind == unpinnedLookupFailed) {
					t.Errorf("unpinned[%d] Err = %v for kind %s", i, got.Err, got.Kind)
				}
				if want.code != "" && errorstest.ReportedCode(got.Err) != want.code {
					t.Errorf("unpinned[%d] Err code = %s, want %s", i, errorstest.ReportedCode(got.Err), want.code)
				}
			}
			if !reflect.DeepEqual(resolver.calls, tt.wantCalls) {
				t.Errorf("resolver calls = %q, want %q", resolver.calls, tt.wantCalls)
			}
		})
	}
}

func TestPlanImagePinsKeepsBlockerAndLookupError(t *testing.T) {
	lookupErr := errors.New(errors.ErrCodeUnauthorized, "resolve image "+planTestApp+": denied")
	resolver := &fakeDigestResolver{errs: map[string]error{planTestApp: lookupErr}}
	plan, err := planImagePins(context.Background(), "example",
		[]bom.PinnableImage{planItem(planTestApp), planBlocked(planTestSidecar)},
		nil, planRender(planTestApp, planTestSidecar), resolver)
	if err != nil {
		t.Fatalf("planImagePins() error = %v", err)
	}
	if len(plan.Unpinned) != 2 {
		t.Fatalf("unpinned = %+v, want two images", plan.Unpinned)
	}
	// StructuredError.Is matches on code alone, so only identity shows that
	// Err is the resolver's own error.
	var gotErr *errors.StructuredError
	if got := plan.Unpinned[0]; !stderrors.As(got.Err, &gotErr) || gotErr != lookupErr {
		t.Errorf("unpinned %q Err = %v, want the lookup error", got.Reference, got.Err)
	}
	if got := plan.Unpinned[1]; got.BlockedBy != planTestBlocker {
		t.Errorf("unpinned %q BlockedBy = %q, want %q", got.Reference, got.BlockedBy, planTestBlocker)
	}
}

func TestPlanImagePinsOtherForms(t *testing.T) {
	twoPins := []*bom.ImagePin{{Tag: pinPath("controller.image.tag")}, {Tag: pinPath("worker.image.tag")}}
	tests := []struct {
		name       string
		item       bom.PinnableImage
		render     []byte
		wantOther  []string
		wantNotPin []string
	}{
		{
			name:   "a single pin item rendered by tag and by digest",
			item:   planItem(pinTestImage),
			render: planRender(pinTestImage, pinTestRepo+"@"+pinTestDigest),
		},
		{
			name:       "a two pin item rendered by tag and by digest",
			item:       planItem(pinTestImage, twoPins...),
			render:     planRender(pinTestImage, pinTestRepo+"@"+pinTestDigest, planTestApp),
			wantOther:  []string{pinTestRepo + "@" + pinTestDigest},
			wantNotPin: []string{planTestApp},
		},
		{
			name:      "a two pin item rendered with a digest beside its tag",
			item:      planItem(pinTestImage, twoPins...),
			render:    planRender(pinTestImage, pinTestImage+"@"+pinTestDigest),
			wantOther: []string{pinTestImage + "@" + pinTestDigest},
		},
		{
			name:       "a two pin item rendered at its tag and another",
			item:       planItem(pinTestImage, twoPins...),
			render:     planRender(pinTestImage, pinTestRepo+":v1.3.0", planTestApp),
			wantOther:  []string{pinTestRepo + ":v1.3.0"},
			wantNotPin: []string{planTestApp, pinTestRepo + ":v1.3.0"},
		},
		{
			name:   "a two pin item rendered at its tag in two spellings",
			item:   planItem("busybox:1.36", twoPins...),
			render: planRender("busybox:1.36", "docker.io/library/busybox:1.36"),
		},
		{
			name:       "a two pin item rendered at another tag in two spellings",
			item:       planItem("busybox:1.36", twoPins...),
			render:     planRender("busybox:1.36", "docker.io/library/busybox:1.37", "busybox:1.37"),
			wantOther:  []string{"busybox:1.37", "docker.io/library/busybox:1.37"},
			wantNotPin: []string{"busybox:1.37"},
		},
		{
			name:       "a two pin item rendered at another tag and by digest",
			item:       planItem(pinTestImage, twoPins...),
			render:     planRender(pinTestRepo+"@"+pinTestDigest, pinTestImage, pinTestRepo+":v1.3.0"),
			wantOther:  []string{pinTestRepo + ":v1.3.0", pinTestRepo + "@" + pinTestDigest},
			wantNotPin: []string{pinTestRepo + ":v1.3.0"},
		},
		{
			name:   "a two pin item beside a mirror of its repository",
			item:   planItem(pinTestImage, twoPins...),
			render: planRender(pinTestImage, "mirror.example.com/example/operator@"+pinTestDigest),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planImagePins(context.Background(), "example", []bom.PinnableImage{tt.item}, nil, tt.render,
				&fakeDigestResolver{})
			if err != nil {
				t.Fatalf("planImagePins() error = %v", err)
			}
			if len(plan.Pins) != 1 {
				t.Fatalf("pins = %+v, want one", plan.Pins)
			}
			if got := plan.Pins[0].OtherForms; !slices.Equal(got, tt.wantOther) {
				t.Errorf("OtherForms = %q, want %q", got, tt.wantOther)
			}
			var notPinned []string
			for _, u := range plan.Unpinned {
				notPinned = append(notPinned, u.Reference)
			}
			if !slices.Equal(notPinned, tt.wantNotPin) {
				t.Errorf("unpinned = %q, want %q", notPinned, tt.wantNotPin)
			}
		})
	}
}

// TestPlanImagePinsOtherFormsAcrossItems overrides the image of one of two
// items the plan uses, and checks that both are pinned and report the user's
// image.
func TestPlanImagePinsOtherFormsAcrossItems(t *testing.T) {
	override := pinTestRepo + ":v9.9.9"
	plan, err := planImagePins(context.Background(), "example", []bom.PinnableImage{
		planGated("a", planItem(pinTestImage)), planGated("b", planItem(pinTestImage)),
	}, planGates(true, true), planRender(pinTestImage, override), &fakeDigestResolver{})
	if err != nil {
		t.Fatalf("planImagePins() error = %v", err)
	}
	if len(plan.Pins) != 2 {
		t.Fatalf("pins = %+v, want two", plan.Pins)
	}
	for i, p := range plan.Pins {
		if !slices.Equal(p.OtherForms, []string{override}) {
			t.Errorf("pins[%d] OtherForms = %q, want %q", i, p.OtherForms, override)
		}
	}
	const wantReason = "the rendered list names its repository only at v1.2.0, not at v9.9.9"
	if len(plan.Unpinned) != 1 || plan.Unpinned[0].Reason != wantReason {
		t.Errorf("unpinned = %+v, want one with reason %q", plan.Unpinned, wantReason)
	}
}

func TestPlanImagePinsContextEnds(t *testing.T) {
	items := []bom.PinnableImage{planItem(pinTestImage), planItem(planTestApp)}
	render := planRender(pinTestImage, planTestApp)
	tests := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		// during runs inside the resolver call. When nil, ctx is canceled
		// before the plan.
		during func(ctx context.Context, cancel context.CancelFunc)
		// results, when set, is what the resolver returns.
		results   []oci.ImageDigest
		wantCode  errors.ErrorCode
		wantCalls int
	}{
		{
			name:     "canceled before the plan",
			ctx:      func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name: "deadline passed before the plan",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			wantCode: errors.ErrCodeTimeout,
		},
		{
			name:      "canceled during the lookups",
			ctx:       func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			during:    func(_ context.Context, cancel context.CancelFunc) { cancel() },
			wantCode:  errors.ErrCodeCanceled,
			wantCalls: 1,
		},
		{
			name: "deadline passed during the lookups",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 10*time.Millisecond)
			},
			during:    func(ctx context.Context, _ context.CancelFunc) { <-ctx.Done() },
			wantCode:  errors.ErrCodeTimeout,
			wantCalls: 1,
		},
		{
			name:   "canceled during lookups that all succeed",
			ctx:    func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			during: func(_ context.Context, cancel context.CancelFunc) { cancel() },
			results: []oci.ImageDigest{
				{Reference: pinTestImage, Digest: pinTestDigest}, {Reference: planTestApp, Digest: pinTestOther},
			},
			wantCode:  errors.ErrCodeCanceled,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The bubble's clock moves only once every goroutine in it is
			// blocked, so a deadline cannot pass before the resolver call.
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := tt.ctx()
				defer cancel()
				resolver := &fakeDigestResolver{results: tt.results}
				if tt.during != nil {
					resolver.during = func() { tt.during(ctx, cancel) }
				} else {
					cancel()
				}
				plan, err := planImagePins(ctx, "example", items, nil, render, resolver)
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if plan != nil {
					t.Errorf("plan = %+v, want nil", plan)
				}
				if len(resolver.calls) != tt.wantCalls {
					t.Errorf("resolver calls = %d, want %d", len(resolver.calls), tt.wantCalls)
				}
			})
		})
	}
}

func TestPlanImagePinsNilResolver(t *testing.T) {
	_, err := planImagePins(context.Background(), "example", []bom.PinnableImage{planItem(pinTestImage)},
		nil, planRender(pinTestImage), nil)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "no digest resolver")

	plan, err := planImagePins(context.Background(), "example", []bom.PinnableImage{planBlocked(pinTestImage)},
		nil, planRender(pinTestImage, planTestApp), nil)
	if err != nil {
		t.Fatalf("planImagePins() with no lookup error = %v", err)
	}
	if len(plan.Unpinned) != 2 {
		t.Errorf("unpinned = %+v, want two images", plan.Unpinned)
	}
}

func TestPlanImagePinsRefuses(t *testing.T) {
	tests := []struct {
		name     string
		items    []bom.PinnableImage
		values   map[string]any
		render   []byte
		results  []oci.ImageDigest
		wantCode errors.ErrorCode
		wantText string
	}{
		{
			name:     "a render that is not YAML",
			render:   []byte("kind: Pod\nspec: [unclosed\n"),
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: "not valid YAML",
		},
		{
			name: "a render with a malformed image descriptor",
			render: []byte("kind: Pod\nspec:\n  image:\n    repository: registry.example.com/x\n" +
				"    digest: not-a-digest\n"),
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: "malformed member",
		},
		{
			name:     "a render with a cyclic YAML alias",
			render:   []byte("kind: Pod\nspec: &a [*a]\n"),
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: "read the images of the rendered chart: a YAML alias in it refers to a node that contains it",
		},
		{
			name:     "a render whose YAML aliases pass the node limit",
			render:   []byte("kind: Pod\n" + yamlaliastest.FanOut{Width: 2, Levels: 40, Leaf: "{image: " + pinTestImage + "}"}.String()),
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: fmt.Sprintf("read the images of the rendered chart: its YAML aliases lead to more than %d nodes",
				defaults.ImageWalkAliasNodeLimit),
		},
		{
			name:     "an item that does not parse",
			items:    []bom.PinnableImage{planItem("registry.example.com/Example/App:v1")},
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: `plan image pins for component "example": rendered image ` +
				`"registry.example.com/Example/App:v1" is not a valid image reference: ` +
				`invalid reference format: repository name (Example/App) must be lowercase`,
		},
		{
			name:     "a gate that is not a bool",
			items:    []bom.PinnableImage{planGated("a", planItem(pinTestImage))},
			values:   map[string]any{"a": map[string]any{"enabled": "yes"}},
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: `plan image pins for component "example": rendered image "` + pinTestImage +
				`": [INVALID_REQUEST] enabledBy "a.enabled" is a string in the values`,
		},
		{
			name:     "a resolver that returns too few results",
			items:    []bom.PinnableImage{planItem(pinTestImage)},
			render:   planRender(pinTestImage),
			results:  []oci.ImageDigest{},
			wantCode: errors.ErrCodeInternal,
			wantText: "returned 0 results for 1 images",
		},
		{
			name:   "a resolver that returns too many results",
			items:  []bom.PinnableImage{planItem(pinTestImage)},
			render: planRender(pinTestImage),
			results: []oci.ImageDigest{
				{Reference: pinTestImage, Digest: pinTestDigest}, {Reference: pinTestImage, Digest: pinTestOther},
			},
			wantCode: errors.ErrCodeInternal,
			wantText: "returned 2 results for 1 images",
		},
		{
			name:   "a resolver that returns results out of order",
			items:  []bom.PinnableImage{planItem(pinTestImage), planItem(planTestApp)},
			render: planRender(pinTestImage, planTestApp),
			results: []oci.ImageDigest{
				{Reference: planTestApp, Digest: pinTestOther}, {Reference: pinTestImage, Digest: pinTestDigest},
			},
			wantCode: errors.ErrCodeInternal,
			wantText: "returned result 1 for",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			render := tt.render
			if render == nil {
				render = planRender(pinTestImage)
			}
			plan, err := planImagePins(context.Background(), "example", tt.items, tt.values, render,
				&fakeDigestResolver{results: tt.results})
			errorstest.WantError(t, err, tt.wantCode, tt.wantText)
			if plan != nil {
				t.Errorf("plan = %+v, want nil", plan)
			}
		})
	}
}

// TestPlanImagePinsQuotesOnlyReferences checks that no reason or error holds
// content of the render other than an image reference.
func TestPlanImagePinsQuotesOnlyReferences(t *testing.T) {
	secretDocs := "---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: creds\nstringData:\n  token: " +
		pinTestSecret + "\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\ndata:\n  conf: |\n" +
		"    password: " + pinTestSecret + "\n"
	withEnv := "---\napiVersion: v1\nkind: Pod\nmetadata:\n  name: env\nspec:\n  containers:\n" +
		"    - name: app\n      image: " + planTestSidecar + "\n      env:\n        - name: TOKEN\n" +
		"          value: " + pinTestSecret + "\n      args: [--token=" + pinTestSecret + "]\n"
	readable := string(planRender(pinTestImage, planTestApp, "registry.example.com/Example/App:v1",
		"registry.example.com/example/unlisted:v1")) + secretDocs + withEnv
	resolver := &fakeDigestResolver{errs: map[string]error{
		planTestApp: errors.New(errors.ErrCodeUnavailable, "resolve image "+planTestApp+": registry unavailable"),
	}}
	items := []bom.PinnableImage{planItem(pinTestImage), planItem(planTestApp), planBlocked(planTestSidecar)}
	plan, err := planImagePins(context.Background(), "example", items, nil, []byte(readable), resolver)
	if err != nil {
		t.Fatalf("planImagePins() error = %v", err)
	}
	if len(plan.Unpinned) != 4 {
		t.Fatalf("unpinned = %+v, want one of each kind", plan.Unpinned)
	}
	for _, u := range plan.Unpinned {
		text := u.Reference + " " + u.Reason
		if u.Err != nil {
			text += " " + u.Err.Error()
		}
		if strings.Contains(text, pinTestSecret) {
			t.Errorf("unpinned %s quotes render content: %s", u.Kind, text)
		}
	}

	unreadable := []string{
		secretDocs + "---\nkind: Pod\nspec: *" + pinTestSecret + "\n",
		secretDocs + "---\nkind: Pod\nspec:\n  image:\n    repository: registry.example.com/x\n" +
			"    digest: " + pinTestSecret + "\n",
		secretDocs + "---\nkind: Pod\nspec: &" + pinTestSecret + " [*" + pinTestSecret + "]\n",
	}
	for _, render := range unreadable {
		_, err := planImagePins(context.Background(), "example", items, nil, []byte(render), &fakeDigestResolver{})
		if err == nil {
			t.Fatalf("planImagePins() error = nil for an unreadable render")
		}
		if strings.Contains(err.Error(), pinTestSecret) {
			t.Errorf("planImagePins() error quotes render content: %v", err)
		}
	}
}

func TestPlanImagePinsPinsAreWritable(t *testing.T) {
	tests := []struct {
		name string
		pin  *bom.ImagePin
	}{
		{"reference", &bom.ImagePin{Reference: pinPath("operator.image")}},
		{"digest", &bom.ImagePin{Digest: pinPath("operator.image.digest")}},
		{"digest with clearTag", &bom.ImagePin{Digest: pinPath("operator.image.digest"),
			ClearTag: pinPath("operator.image.tag")}},
		{"sha256Hex", &bom.ImagePin{SHA256Hex: pinPath("operator.image.sha")}},
		{"tag", &bom.ImagePin{Tag: pinPath("operator.image.tag")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planImagePins(context.Background(), "example",
				[]bom.PinnableImage{planItem(pinTestImage, tt.pin)}, nil, planRender(pinTestImage), &fakeDigestResolver{})
			if err != nil {
				t.Fatalf("planImagePins() error = %v", err)
			}
			if len(plan.Pins) != 1 {
				t.Fatalf("pins = %+v, want one", plan.Pins)
			}
			if err := pinImage(map[string]any{}, plan.Pins[0].Item, plan.Pins[0].Digest); err != nil {
				t.Errorf("pinImage() error = %v", err)
			}
		})
	}
}

// TestPlanImagePinsDeclaredLists plans each recorded rendered list against a
// render that shows its images by tag, and checks that every item with pins
// is pinned in a form pinImage accepts and every blocked item is
// blocked.
func TestPlanImagePinsDeclaredLists(t *testing.T) {
	files, err := fs.Glob(recipes.FS, "components/*/"+bom.DeclaredImagesFile)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	covered := map[string]bool{}
	for _, file := range files {
		component := path.Base(path.Dir(file))
		data, err := fs.ReadFile(recipes.FS, file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		declared, err := bom.ParseDeclaredImages(component, data)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, chart := range declared.Charts {
			if len(chart.Rendered) == 0 {
				continue
			}
			t.Run(component+"@"+chart.SourceVersion, func(t *testing.T) {
				var images []string
				var items []bom.PinnableImage
				values := map[string]any{}
				for _, item := range chart.Rendered {
					images = append(images, item.Image)
					items = append(items, item.PinnableImage())
					if gateErr := pkgcomponent.ApplyTypedOverrides(values, bom.GateValues(item.EnabledBy)); gateErr != nil {
						t.Fatalf("turn on the gate of %s: %v", item.Image, gateErr)
					}
				}
				resolver := &fakeDigestResolver{}
				plan, err := planImagePins(context.Background(), component, items, values, planRender(images...),
					resolver)
				if err != nil {
					t.Fatalf("planImagePins() error = %v", err)
				}
				pinned := 0
				blocked := sets.New[string]() // each image with each of its blockers
				for _, item := range chart.Rendered {
					if item.BlockedBy == nil {
						pinned++
						continue
					}
					ref, refErr := bom.ParseNormalizedImageRef(item.Image)
					if refErr != nil {
						t.Fatalf("ParseNormalizedImageRef(%q) error = %v", item.Image, refErr)
					}
					blocked.Insert(ref.Normalized + " " + *item.BlockedBy)
				}
				if len(plan.Pins) != pinned || len(plan.Unpinned) != blocked.Len() {
					t.Fatalf("plan = %+v, want %d pins and %d blocked", plan, pinned, blocked.Len())
				}
				for _, u := range plan.Unpinned {
					if u.Kind != unpinnedBlockedUpstream {
						t.Errorf("unpinned %q kind = %s, want %s", u.Reference, u.Kind, unpinnedBlockedUpstream)
					}
				}
				for _, p := range plan.Pins {
					if err := pinImage(map[string]any{}, p.Item, p.Digest); err != nil {
						t.Errorf("pinImage(%q) error = %v", p.Item.Image, err)
					}
				}
				if pinned > 0 && len(resolver.calls) != 1 {
					t.Errorf("resolver calls = %d, want 1", len(resolver.calls))
				}
			})
			covered[component] = true
		}
	}
	if len(covered) == 0 {
		t.Errorf("no component records a rendered list to plan")
	}
}
