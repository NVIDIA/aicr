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

package main

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm"
)

var fakePinnedImage = "example.com/op/pinned:1.0.0@sha256:" + strings.Repeat("a", 64)

// fakeChart renders one Deployment container per name in images:
//   - app, sidecar, agent and blocked render example.com/op/<name>:1.0.0.
//   - hub renders a Docker Hub image by its short name, and hubfull renders
//     the same image by its full name.
//   - bare renders an image with no tag.
//   - shortbare renders a Docker Hub short name with no tag, and shortlatest
//     renders it tagged latest.
//   - broken renders a reference with an empty tag, which does not parse.
//   - digestonly renders an image pinned by digest with no tag.
//   - pinned renders an image already pinned by digest, with its tag.
//
// With failDefault set, a render fails. extra holds YAML documents the render
// appends.
type fakeChart struct {
	images      []string
	extra       string
	failDefault bool
	inputs      []helm.ChartInput
}

// clusterPolicyDrivers is a ClusterPolicy with an enabled driver descriptor
// and a disabled GDS one.
const clusterPolicyDrivers = `apiVersion: nvidia.com/v1
kind: ClusterPolicy
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: "580.65.06"
  gds:
    enabled: false
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: "2.26.6"
`

func (f *fakeChart) Render(_ context.Context, in helm.ChartInput) ([]byte, error) {
	f.inputs = append(f.inputs, in)
	if f.failDefault {
		return nil, stderrors.New("chart not found")
	}
	var b strings.Builder
	b.WriteString("apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n")
	for _, name := range f.images {
		image := "example.com/op/" + name + ":1.0.0"
		switch name {
		case "hub":
			image = "busybox:1.36"
		case "hubfull":
			image = "docker.io/library/busybox:1.36"
		case "bare":
			image = "example.com/op/bare"
		case "shortbare":
			image = "busybox"
		case "shortlatest":
			image = "busybox:latest"
		case "broken":
			image = "example.com/op/broken:"
		case "digestonly":
			image = "example.com/op/digestonly@sha256:" + strings.Repeat("b", 64)
		case "pinned":
			image = fakePinnedImage
		}
		fmt.Fprintf(&b, "      - name: %s\n        image: %q\n", name, image)
	}
	if f.extra != "" {
		b.WriteString("---\n" + f.extra)
	}
	return []byte(b.String()), nil
}

func (f *fakeChart) defaultRender(t *testing.T) []byte {
	t.Helper()
	out, err := (&fakeChart{images: f.images, extra: f.extra}).Render(context.Background(), helm.ChartInput{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return out
}

var baseImages = []string{"app", "sidecar", "agent", "pinned", "blocked"}

const (
	appItem     = `{image: "example.com/op/app:1.0.0", pins: [{reference: app.image}]}`
	sidecarItem = `{image: "example.com/op/sidecar:1.0.0", pins: [{tag: sidecar.tag}]}`
	agentItem   = `{image: "example.com/op/agent:1.0.0", pins: [{digest: agent.digest, clearTag: agent.tag}]}`
	blockedItem = `{image: "example.com/op/blocked:1.0.0", blockedBy: "https://github.com/example/op/issues/1"}`
)

// renderedFixture returns an images.yaml for component op whose entries at
// versions 1.0.0 and 2.0.0 of helmOp's chart both have items as their
// rendered list.
func renderedFixture(items ...string) string {
	return renderedVersions(items, items)
}

// renderedVersions returns an images.yaml for component op whose entry at
// version 1.0.0 of helmOp's chart has v1 as its rendered list, and whose entry
// at 2.0.0 has v2.
func renderedVersions(v1, v2 []string) string {
	return `component: op
charts:
  - {repository: https://charts.example.com, chart: example/op, sourceVersion: 1.0.0, rendered: [` +
		strings.Join(v1, ", ") + `]}
  - {repository: https://charts.example.com, chart: example/op, sourceVersion: 2.0.0, rendered: [` +
		strings.Join(v2, ", ") + `]}
`
}

func TestVerifyRenderedPins(t *testing.T) {
	tests := []struct {
		name     string
		file     string // images.yaml of op, none when empty
		images   []string
		extra    string   // YAML documents the render appends
		wantMsgs []string // substrings of the error, none when it passes
		wantOnce string   // a substring the error contains exactly once
	}{
		{
			name:   "complete list with each pin form and a blockedBy item",
			file:   renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images: baseImages,
		},
		{
			name:   "image listed in another spelling than the chart renders",
			file:   renderedFixture(`{image: "docker.io/library/busybox:1.36", pins: [{tag: hub.tag}]}`),
			images: []string{"hub"},
		},
		{
			name:   "image listed by its short name, which the chart renders by its full name",
			file:   renderedFixture(`{image: "busybox:1.36", pins: [{tag: hub.tag}]}`),
			images: []string{"hubfull"},
		},
		{
			name:   "image the chart renders with no tag",
			file:   renderedFixture(`{image: "example.com/op/bare:latest", blockedBy: "https://example.com/1"}`),
			images: []string{"bare"},
		},
		{
			name:   "incomplete list",
			file:   renderedFixture(appItem, sidecarItem, agentItem),
			images: baseImages,
			wantMsgs: []string{`component "op" chart https://charts.example.com op@1.0.0: the rendered list in ` +
				`recipes/components/op/images.yaml does not match the chart`,
				`the chart renders image "example.com/op/blocked:1.0.0", which the list does not name. ` +
					`Add an item for "example.com/op/blocked:1.0.0" with the values path that pins it, or a blockedBy URL`},
		},
		{
			name:   "unlisted image the chart renders with no tag",
			file:   renderedFixture(blockedItem),
			images: []string{"bare", "blocked"},
			wantMsgs: []string{`the chart renders image "example.com/op/bare", which the list does not name. ` +
				`Add an item for "example.com/op/bare:latest"`},
		},
		// The check covers the images the BOM lists, and the BOM skips a
		// reference with no tag, no digest and no registry host.
		{
			name:   "short name with no tag is not checked",
			file:   renderedFixture(blockedItem),
			images: []string{"shortbare", "blocked"},
		},
		{
			name:     "short name with no tag cannot have an item",
			file:     renderedFixture(blockedItem, `{image: "busybox:latest", blockedBy: "https://example.com/1"}`),
			images:   []string{"shortbare", "blocked"},
			wantMsgs: []string{`image "busybox:latest" is listed but the chart does not render it`},
		},
		{
			name:   "short name tagged latest is checked",
			file:   renderedFixture(blockedItem),
			images: []string{"shortlatest", "blocked"},
			wantMsgs: []string{`the chart renders image "busybox:latest", which the list does not name. ` +
				`Add an item for "busybox:latest"`},
		},
		{
			name:   "driver descriptors need no item",
			file:   renderedFixture(blockedItem),
			images: []string{"blocked"},
			extra:  clusterPolicyDrivers,
		},
		{
			name:   "unlisted image the chart renders in two spellings",
			file:   renderedFixture(blockedItem),
			images: []string{"hub", "hubfull", "blocked"},
			wantMsgs: []string{`the chart renders image "busybox:1.36", which the list does not name. ` +
				`Add an item for "busybox:1.36"`},
			wantOnce: "which the list does not name",
		},
		{
			name:   "images already pinned by digest need no item",
			file:   renderedFixture(blockedItem),
			images: []string{"blocked", "pinned", "digestonly"},
		},
		{
			name:   "rendered reference that does not parse",
			file:   renderedFixture(blockedItem),
			images: []string{"broken", "blocked"},
			wantMsgs: []string{`the chart renders "example.com/op/broken:", which is not a valid image reference ` +
				`(invalid reference format). Fix the values that build it`},
		},
		{
			name:     "item naming by tag an image the chart renders pinned by digest",
			file:     renderedFixture(blockedItem, `{image: "example.com/op/pinned:1.0.0", pins: [{tag: pinned.tag}]}`),
			images:   []string{"blocked", "pinned"},
			wantMsgs: []string{`image "example.com/op/pinned:1.0.0" is listed but the chart does not render it`},
		},
		{
			name:   "every mismatch in one error",
			file:   renderedFixture(appItem, sidecarItem, blockedItem, `{image: "example.com/op/gone:1.0.0", pins: [{tag: gone.tag}]}`),
			images: baseImages,
			wantMsgs: []string{`image "example.com/op/gone:1.0.0" is listed but the chart does not render it`,
				`the chart renders image "example.com/op/agent:1.0.0", which the list does not name`},
		},
		{
			name:   "stale item",
			file:   renderedFixture(appItem, sidecarItem, agentItem, blockedItem, `{image: "example.com/op/gone:1.0.0", pins: [{tag: gone.tag}]}`),
			images: baseImages,
			wantMsgs: []string{`image "example.com/op/gone:1.0.0" is listed but the chart does not render it. ` +
				`Remove its item, or correct the image to the reference the chart renders`},
		},
		{
			name: "entry with no rendered list",
			file: `component: op
charts:
  - {repository: https://charts.example.com, chart: example/op, sourceVersion: 1.0.0, launched: [{image: "example.com/op/initc:1.0.0", source: env}]}
`,
			images: baseImages,
		},
		{
			name:   "no images.yaml",
			images: baseImages,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := declaredTree(t, tt.file)
			chart := &fakeChart{images: tt.images, extra: tt.extra}
			err := verifyRenderedPins(root, helmOp(), chart.defaultRender(t))
			if len(tt.wantMsgs) == 0 {
				if err != nil {
					t.Fatalf("verifyRenderedPins() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsgs[0])
			if err == nil {
				return
			}
			for _, msg := range tt.wantMsgs[1:] {
				if !strings.Contains(err.Error(), msg) {
					t.Errorf("error = %q, want it to contain %q", err, msg)
				}
			}
			if tt.wantOnce != "" && strings.Count(err.Error(), tt.wantOnce) != 1 {
				t.Errorf("error = %q, want it to contain %q once", err, tt.wantOnce)
			}
		})
	}
}

func TestVerifyRenderedPinsErrors(t *testing.T) {
	render := (&fakeChart{images: baseImages}).defaultRender(t)
	unlisted := helmOp()
	unlisted.Helm.DefaultVersion = "3.0.0"
	tests := []struct {
		name    string
		file    string
		c       component
		render  []byte
		wantMsg string
	}{
		{"version with no entry", renderedFixture(appItem), unlisted, render,
			"no entry for chart https://charts.example.com op@3.0.0"},
		{"invalid images.yaml", "component: op\nbogus: 1\n", helmOp(), render, "parse declared images"},
		{"render that is not YAML", renderedFixture(appItem), helmOp(), []byte(":\n  - [\n"),
			"read images of the default render"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyRenderedPins(declaredTree(t, tt.file), tt.c, tt.render)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestSurveyComponentChecksRenderedPins(t *testing.T) {
	complete := renderedFixture(appItem, sidecarItem, agentItem, blockedItem,
		`{image: "docker.io/library/busybox:1.36", blockedBy: "https://example.com/1"}`)
	incomplete := renderedFixture(appItem, sidecarItem, agentItem)
	images := append(slices.Clone(baseImages), "hub")
	tests := []struct {
		name        string
		file        string
		skipHelm    bool
		failDefault bool
		wantImages  []string // nil when the survey fails
		wantMsg     string
		wantRenders int
	}{
		{
			name: "entry with rendered only adds no images", file: complete, wantRenders: 1,
			wantImages: []string{"busybox:1.36", "example.com/op/agent:1.0.0", "example.com/op/app:1.0.0",
				"example.com/op/blocked:1.0.0", fakePinnedImage, "example.com/op/sidecar:1.0.0"},
		},
		{
			name: "mismatched list fails the survey", file: incomplete, wantRenders: 1,
			wantMsg: `the chart renders image "example.com/op/blocked:1.0.0", which the list does not name`,
		},
		{name: "skip-helm does not run the check", file: incomplete, skipHelm: true, wantImages: []string{}},
		{name: "failed default render does not run the check", file: incomplete, failDefault: true,
			wantRenders: 1, wantImages: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart := &fakeChart{images: images, failDefault: tt.failDefault}
			res, err := surveyComponent(context.Background(), declaredTree(t, tt.file), helmOp(), chart, tt.skipHelm, catalogDriverTargets{})
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
			} else if err != nil {
				t.Fatalf("surveyComponent() error = %v", err)
			}
			if tt.wantImages != nil && !slices.Equal(res.Images, tt.wantImages) {
				t.Errorf("images = %v, want %v", res.Images, tt.wantImages)
			}
			if tt.failDefault && len(res.Warnings) == 0 {
				t.Error("failed default render left no warning")
			}
			if len(chart.inputs) != tt.wantRenders {
				t.Errorf("renders = %d, want %d", len(chart.inputs), tt.wantRenders)
			}
		})
	}
}

func TestSurveyVariantChecksRenderedPins(t *testing.T) {
	variant := bom.VariantResult{Name: "op", Version: "2.0.0", Sources: []string{"aks"}}

	complete := []string{appItem, sidecarItem, agentItem, blockedItem}
	incomplete := []string{appItem, sidecarItem, agentItem}

	chart := &fakeChart{images: baseImages}
	root := declaredTree(t, renderedVersions(incomplete, complete))
	if _, err := surveyVariant(context.Background(), root, variant, helmOp(), chart, false, catalogDriverTargets{}); err != nil {
		t.Fatalf("surveyVariant() error = %v", err)
	}
	if len(chart.inputs) != 1 || chart.inputs[0].Version != "2.0.0" {
		t.Errorf("renders = %+v, want one at the variant version 2.0.0", chart.inputs)
	}

	root = declaredTree(t, renderedVersions(complete, incomplete))
	_, err := surveyVariant(context.Background(), root, variant, helmOp(), &fakeChart{images: baseImages}, false,
		catalogDriverTargets{})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
		`component "op" chart https://charts.example.com op@2.0.0: the rendered list`)
}
