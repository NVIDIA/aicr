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
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/valuepath"
)

var fakePinnedImage = "example.com/op/pinned:1.0.0@sha256:" + strings.Repeat("a", 64)

// fakeChart renders one Deployment container per name in images, reading
// the values a chart would:
//   - app, app2 and app3 read app.image, app2.image and app3.image as the
//     whole reference.
//   - app2side renders the app2 image, reading app2side.tag.
//   - optional renders only when optional.image is set, reading it as the
//     whole reference.
//   - toggled renders example.com/op/toggled:1.0.0 only when app.image is set,
//     and vanish renders example.com/op/vanish:1.0.0 only when it is not.
//   - respelled renders busybox:1.36, by its full name when app.image is set.
//   - twin1 and twin2 render example.com/op/twin, tagged 1 and 2. twin1 reads
//     twin1.digest, and twin1.tag unless it is empty. twin2 reads twin2.image
//     as the whole reference, and otherwise twin2.tag.
//   - sidecar reads sidecar.tag.
//   - agent reads agent.digest, and agent.tag unless it is empty.
//   - logger1 and logger2 render example.com/op/logger, reading logger.a.tag
//     and logger.b.tag.
//   - x and y both read global.tag.
//   - fixed renders the sidecar image at a tag no value sets.
//   - helper reads agent.tag.
//   - hub renders a Docker Hub image by its short name, and hubfull renders
//     the same image by its full name. Both read hub.tag.
//   - dropper reads dropper.digest, and drops the tag when it is set.
//   - vtag reads vtag.tag and prefixes it with v.
//   - bare renders an image with no tag.
//   - shortbare renders a Docker Hub short name with no tag, and shortlatest
//     renders it tagged latest.
//   - broken renders a reference with an empty tag, which does not parse.
//   - digestonly renders an image pinned by digest with no tag.
//   - pinned renders an image already pinned by digest, with its tag.
//   - any other name renders example.com/op/<name>:1.0.0, which no value sets.
//
// gated holds the names a chart value adds to images when it is on, and with a
// leading "-" the ones it removes. on lists the values that are on unless the
// inline values turn them off.
//
// unnamed renders the containers without names, so their sites name them by
// index. sameName names every container same. extra holds YAML documents the
// render appends. A render without values returns defaultErr when it is set. A
// render with values returns probeErr when it is set, after the first spared
// renders, and otherwise probeOut when that is set.
type fakeChart struct {
	images     []string
	gated      map[string][]string
	on         []string
	unnamed    bool
	sameName   bool
	extra      string
	defaultErr error
	probeErr   error
	spared     int
	probeOut   string
	inputs     []helm.ChartInput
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
	switch {
	case in.Values == nil && f.defaultErr != nil:
		return nil, f.defaultErr
	case in.Values != nil && f.probeErr != nil && len(f.inputs) > f.spared:
		return nil, f.probeErr
	case in.Values != nil && f.probeOut != "":
		return []byte(f.probeOut), nil
	}
	value := func(valuePath, def string) string {
		if v, ok := valuepath.Get(in.Values, valuePath); ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return def
	}
	var b strings.Builder
	b.WriteString("apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n")
	names := slices.Clone(f.images)
	for _, gate := range slices.Sorted(maps.Keys(f.gated)) {
		on := slices.Contains(f.on, gate)
		if v, ok := valuepath.Get(in.Values, gate); ok {
			on = v == true
		}
		if !on {
			continue
		}
		for _, name := range f.gated[gate] {
			if removed, ok := strings.CutPrefix(name, "-"); ok {
				names = slices.DeleteFunc(names, func(n string) bool { return n == removed })
				continue
			}
			names = append(names, name)
		}
	}
	for _, name := range names {
		image := "example.com/op/" + name + ":1.0.0"
		switch name {
		case "app", "app2", "app3":
			image = value(name+".image", image)
		case "app2side":
			image = "example.com/op/app2:" + value("app2side.tag", "1.0.0")
		case "twin1":
			tag := value("twin1.tag", "1")
			image = "example.com/op/twin:" + tag
			if d := value("twin1.digest", ""); d != "" {
				image = "example.com/op/twin@" + d
				if tag != "" {
					image = "example.com/op/twin:" + tag + "@" + d
				}
			}
		case "twin2":
			image = value("twin2.image", "example.com/op/twin:"+value("twin2.tag", "2"))
		case "sidecar":
			image = "example.com/op/sidecar:" + value("sidecar.tag", "1.0.0")
		case "agent":
			tag := value("agent.tag", "1.0.0")
			image = "example.com/op/agent:" + tag
			if d := value("agent.digest", ""); d != "" {
				image = "example.com/op/agent@" + d
				if tag != "" {
					image = "example.com/op/agent:" + tag + "@" + d
				}
			}
		case "logger1":
			image = "example.com/op/logger:" + value("logger.a.tag", "1.0.0")
		case "logger2":
			image = "example.com/op/logger:" + value("logger.b.tag", "1.0.0")
		case "x", "y":
			image = "example.com/op/" + name + ":" + value("global.tag", "1.0.0")
		case "fixed":
			image = "example.com/op/sidecar:1.0.0"
		case "helper":
			image = "example.com/op/helper:" + value("agent.tag", "1.0.0")
		case "hub":
			image = "busybox:" + value("hub.tag", "1.36")
		case "hubfull":
			image = "docker.io/library/busybox:" + value("hub.tag", "1.36")
		case "dropper":
			if d := value("dropper.digest", ""); d != "" {
				image = "example.com/op/dropper@" + d
			}
		case "vtag":
			image = "example.com/op/vtag:v" + value("vtag.tag", "1.0.0")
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
		case "optional":
			image = value("optional.image", "")
		case "toggled":
			if value("app.image", "") == "" {
				image = ""
			}
		case "vanish":
			if value("app.image", "") != "" {
				image = ""
			}
		case "respelled":
			image = "busybox:1.36"
			if value("app.image", "") != "" {
				image = "docker.io/library/busybox:1.36"
			}
		}
		if image == "" {
			continue
		}
		switch {
		case f.unnamed:
			fmt.Fprintf(&b, "      - image: %q\n", image)
		case f.sameName:
			fmt.Fprintf(&b, "      - name: same\n        image: %q\n", image)
		default:
			fmt.Fprintf(&b, "      - name: %s\n        image: %q\n", name, image)
		}
	}
	if f.extra != "" {
		b.WriteString("---\n" + f.extra)
	}
	return []byte(b.String()), nil
}

func (f *fakeChart) defaultRender(t *testing.T) []byte {
	t.Helper()
	out, err := (&fakeChart{images: f.images, gated: f.gated, on: f.on, unnamed: f.unnamed, sameName: f.sameName,
		extra: f.extra}).Render(context.Background(), helm.ChartInput{})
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

// blockedPod returns a Pod of the given name that runs blockedItem's image and
// passes example.com/op/blocked at tag passed in a flag and an env entry.
func blockedPod(name, passed string) string {
	return "apiVersion: v1\nkind: Pod\nmetadata: {name: " + name +
		"}\nspec: {containers: [{name: test, image: example.com/op/blocked:1.0.0, " +
		"args: [--helper=example.com/op/blocked:" + passed + "], " +
		"env: [{name: HELPER, value: example.com/op/blocked:" + passed + "}]}]}\n"
}

func TestVerifyRenderedPins(t *testing.T) {
	appProbe := probeDigest("example.com/op/app:1.0.0", 0)
	sidecarProbe := probeDigest("example.com/op/sidecar:1.0.0", 0)
	agentProbe := probeDigest("example.com/op/agent:1.0.0", 0)
	loggerProbe0 := probeDigest("example.com/op/logger:1.0.0", 0)
	loggerProbe1 := probeDigest("example.com/op/logger:1.0.0", 1)
	app2Probe := probeDigest("example.com/op/app2:1.0.0", 0)
	appProbe1 := probeDigest("example.com/op/app:1.0.0", 1)
	app2Item := `{image: "example.com/op/app2:1.0.0", pins: [{reference: app2.image}]}`
	appValues := map[string]any{"app": map[string]any{"image": "example.com/op/app@" + appProbe}}
	pinnedApp := "apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n" +
		"      - {name: app, image: example.com/op/app@" + appProbe + "}\n---\n"
	manyImages, manyItems := make([]string, 0, 25), make([]string, 0, 25)
	for i := range 25 {
		name := fmt.Sprintf("n%02d", i)
		manyImages = append(manyImages, name)
		manyItems = append(manyItems, `{image: "example.com/op/`+name+`:1.0.0", blockedBy: "https://example.com/1"}`)
	}
	app2Values := map[string]any{"app2": map[string]any{"image": "example.com/op/app2@" + app2Probe}}
	tests := []struct {
		name       string
		file       string // images.yaml of op, none when empty
		images     []string
		unnamed    bool           // render the containers without names
		sameName   bool           // name every container same
		extra      string         // YAML documents the render appends
		probeErr   error          // error of the probe render
		probeOut   string         // output of the probe render, the chart's when empty
		wantMsgs   []string       // substrings of the error, none when it passes
		wantOnce   string         // a substring the error contains exactly once
		wantNot    string         // a substring the error does not contain
		wantProbe  map[string]any // values of the probe render, unchecked when nil
		wantRender int            // renders the check makes
	}{
		{
			name:   "complete list with each pin form and a blockedBy item",
			file:   renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images: baseImages,
			wantProbe: map[string]any{
				"app":     map[string]any{"image": "example.com/op/app@" + appProbe},
				"sidecar": map[string]any{"tag": "1.0.0@" + sidecarProbe},
				"agent":   map[string]any{"digest": agentProbe, "tag": ""},
			},
			wantRender: 1,
		},
		{
			name:       "digest form that keeps the tag",
			file:       renderedFixture(`{image: "example.com/op/agent:1.0.0", pins: [{digest: agent.digest}]}`),
			images:     []string{"agent"},
			wantProbe:  map[string]any{"agent": map[string]any{"digest": agentProbe}},
			wantRender: 1,
		},
		{
			name:   "one image at two values paths, each pinned",
			file:   renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.b.tag}]}`),
			images: []string{"logger1", "logger2"},
			wantProbe: map[string]any{"logger": map[string]any{
				"a": map[string]any{"tag": "1.0.0@" + loggerProbe0},
				"b": map[string]any{"tag": "1.0.0@" + loggerProbe1},
			}},
			wantRender: 1,
		},
		{
			name:       "one image twice in a list found by index, each pinned",
			file:       renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.b.tag}]}`),
			images:     []string{"logger1", "logger2"},
			unnamed:    true,
			wantRender: 1,
		},
		{
			name:       "one image at two values paths, one pinned",
			file:       renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}]}`),
			images:     []string{"logger1", "logger2"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/logger:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[logger2].image ` +
				`still renders "example.com/op/logger:1.0.0" after writing a probe digest through each of its pins. Add a pin ` +
				`for the value that renders it there`},
		},
		{
			name:       "second pin of an item that pins nothing",
			file:       renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.c.tag}]}`),
			images:     []string{"logger1", "logger2"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/logger:1.0.0" with pin tag logger.c.tag: writing probe digest ` +
				loggerProbe1 + " does not render the image at that digest",
				`image "example.com/op/logger:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[logger2].image still renders`},
			wantOnce: "does not render the image at that digest",
		},
		// A reference pin writes its own repository, and within one repository a
		// tag pin or a digest pin with clearTag decides the image too, so these
		// swaps fail only because each site is compared with the default render.
		{
			name:       "two reference items with correct paths",
			file:       renderedFixture(appItem, app2Item),
			images:     []string{"app", "app2"},
			wantRender: 1,
			wantProbe:  map[string]any{"app": appValues["app"], "app2": app2Values["app2"]},
		},
		{
			name: "two reference items with swapped paths",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", pins: [{reference: app.image}]}`),
			images:     []string{"app", "app2"},
			wantRender: 1,
			wantMsgs: []string{
				`image "example.com/op/app:1.0.0" with pin reference app2.image: writing probe digest ` + appProbe +
					` renders example.com/op/app@` + appProbe + ` at apps/v1 Deployment:spec.template.spec.containers[app2].image, ` +
					`which held image "example.com/op/app2:1.0.0" in the default render. The path sets that image`,
				`image "example.com/op/app2:1.0.0" with pin reference app.image: writing probe digest ` + app2Probe +
					` renders example.com/op/app2@` + app2Probe + ` at apps/v1 Deployment:spec.template.spec.containers[app].image, ` +
					`which held image "example.com/op/app:1.0.0" in the default render`,
			},
			wantNot: "the pins written: ",
		},
		{
			name: "three reference items with rotated paths",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", pins: [{reference: app3.image}]}`,
				`{image: "example.com/op/app3:1.0.0", pins: [{reference: app.image}]}`),
			images:     []string{"app", "app2", "app3"},
			wantRender: 1,
			wantMsgs: []string{
				`at apps/v1 Deployment:spec.template.spec.containers[app2].image, which held image "example.com/op/app2:1.0.0"`,
				`at apps/v1 Deployment:spec.template.spec.containers[app3].image, which held image "example.com/op/app3:1.0.0"`,
				`at apps/v1 Deployment:spec.template.spec.containers[app].image, which held image "example.com/op/app:1.0.0"`,
			},
		},
		{
			name: "tag form swap within one repository",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{tag: twin2.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{tag: twin1.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 1,
			wantMsgs: []string{
				`at apps/v1 Deployment:spec.template.spec.containers[twin1].image, which held image "example.com/op/twin:1"`,
				`at apps/v1 Deployment:spec.template.spec.containers[twin2].image, which held image "example.com/op/twin:2"`,
			},
		},
		{
			name: "tag form pair within one repository with correct paths",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{tag: twin1.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{tag: twin2.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 1,
		},
		{
			name: "digest with clearTag and reference swapped within one repository",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{reference: twin2.image}]}`,
				`{image: "example.com/op/twin:2", pins: [{digest: twin1.digest, clearTag: twin1.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 1,
			wantMsgs: []string{
				`at apps/v1 Deployment:spec.template.spec.containers[twin1].image, which held image "example.com/op/twin:1"`,
				`at apps/v1 Deployment:spec.template.spec.containers[twin2].image, which held image "example.com/op/twin:2"`,
			},
		},
		{
			name: "digest with clearTag and reference within one repository with correct paths",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{digest: twin1.digest, clearTag: twin1.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{reference: twin2.image}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 1,
		},
		// app2 also renders at app2side, so it stays in the render while app's
		// extra pin replaces it at containers[app2].
		{
			name: "extra pin that sets a value of an image whose own pin covers its other value",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app.image}, {reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", pins: [{tag: app2side.tag}]}`),
			images:     []string{"app", "app2", "app2side"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/app:1.0.0" with pin reference app2.image: writing probe digest ` +
				appProbe1 + ` renders example.com/op/app@` + appProbe1 + ` at apps/v1 Deployment:spec.template.spec.containers[app2].image, ` +
				`which held image "example.com/op/app2:1.0.0" in the default render`},
		},
		{
			name:       "pin that renders a value the default render does not show",
			file:       renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app.image}, {reference: optional.image}]}`),
			images:     []string{"app", "optional"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/app:1.0.0" with pin reference optional.image: writing probe digest ` +
				appProbe1 + ` renders example.com/op/app@` + appProbe1 + ` at apps/v1 Deployment:spec.template.spec.containers[optional].image, ` +
				`which shows no image in the default render`},
		},
		{
			name:       "probe values that add an image",
			file:       renderedFixture(appItem),
			images:     []string{"app", "toggled"},
			wantRender: 1,
			wantMsgs: []string{`writing the probe digests renders image "example.com/op/toggled:1.0.0" at ` +
				`apps/v1 Deployment:spec.template.spec.containers[toggled].image, which shows no image in the default render`,
				`the pins written: image "example.com/op/app:1.0.0" with pin reference app.image`},
			wantOnce: "the pins written: ",
		},
		{
			name:       "probe values that remove an image no pin writes",
			file:       renderedFixture(appItem, `{image: "example.com/op/vanish:1.0.0", blockedBy: "https://example.com/1"}`),
			images:     []string{"app", "vanish"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/vanish:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[vanish].image, ` +
				`which no pin writes, renders no image after writing the probe digests`},
		},
		{
			name:       "probe values that respell an image no pin writes",
			file:       renderedFixture(appItem, `{image: "busybox:1.36", blockedBy: "https://example.com/1"}`),
			images:     []string{"app", "respelled"},
			wantRender: 1,
		},
		{
			name:   "probe digest at its own site under another repository",
			file:   renderedFixture(appItem),
			images: []string{"app"},
			probeOut: "apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n" +
				"      - name: app\n        image: \"example.com/op/other@" + appProbe + "\"\n",
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/app:1.0.0" with pin reference app.image: writing probe digest ` +
				appProbe + ` renders example.com/op/other@` + appProbe + ` at apps/v1 Deployment:spec.template.spec.` +
				`containers[app].image, a reference the form does not give`},
		},
		{
			name:       "two pinned images of different repositories found by index",
			file:       renderedFixture(appItem, sidecarItem),
			images:     []string{"app", "sidecar"},
			unnamed:    true,
			wantRender: 1,
			wantMsgs: []string{`pinned images "example.com/op/app:1.0.0" and "example.com/op/sidecar:1.0.0" are placed by ` +
				`position in apps/v1 Deployment:spec.template.spec.containers, so the probe cannot tell`,
				"give the others a blockedBy URL for the upstream issue asking the chart to name those entries"},
		},
		{
			name: "one pin at another entry's value in a list found by index that reorders",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", blockedBy: "https://example.com/1"}`),
			images:  []string{"app", "app2"},
			unnamed: true,
			probeOut: "apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n" +
				"      - image: \"example.com/op/app@" + appProbe + "\"\n      - image: \"example.com/op/app:1.0.0\"\n",
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/app2:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[1].image, ` +
				`which no pin writes, renders "example.com/op/app:1.0.0" after writing the probe digests`},
		},
		{
			name:       "two pinned images in containers that share a name",
			file:       renderedFixture(appItem, sidecarItem),
			images:     []string{"app", "sidecar"},
			sameName:   true,
			wantRender: 1,
			wantMsgs: []string{`pinned images "example.com/op/app:1.0.0" and "example.com/op/sidecar:1.0.0" are placed by ` +
				`position in apps/v1 Deployment:spec.template.spec.containers[same].image, so the probe cannot tell`},
		},
		{
			name:       "default render with a YAML alias",
			file:       renderedFixture(appItem),
			images:     []string{"app"},
			extra:      "kind: ConfigMap\ndata:\n  a: &a x\n  image: *a\n",
			wantRender: 0,
			wantMsgs: []string{"read image sites of the default render",
				"image sites are not read from a document with an image key and an alias", "give each item whose pins the probe writes a blockedBy URL"},
		},
		{
			name:       "YAML alias in an object with no image key",
			file:       renderedFixture(appItem),
			images:     []string{"app"},
			extra:      "kind: ConfigMap\ndata:\n  a: &a x\n  b: *a\n",
			wantRender: 1,
		},
		{
			name:   "default render with a YAML alias and no pins",
			file:   renderedFixture(blockedItem),
			images: []string{"blocked"},
			extra:  "kind: ConfigMap\ndata:\n  a: &a x\n  image: *a\n",
		},
		{
			name: "one pinned and one blockedBy image of one repository found by index",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{tag: twin1.tag}]}`,
				`{image: "example.com/op/twin:2", blockedBy: "https://example.com/1"}`),
			images:     []string{"twin1", "twin2"},
			unnamed:    true,
			wantRender: 1,
		},
		{
			name:       "image listed in another spelling than the chart renders",
			file:       renderedFixture(`{image: "docker.io/library/busybox:1.36", pins: [{tag: hub.tag}]}`),
			images:     []string{"hub"},
			wantRender: 1,
		},
		{
			name:       "image listed by its short name, which the chart renders by its full name",
			file:       renderedFixture(`{image: "busybox:1.36", pins: [{tag: hub.tag}]}`),
			images:     []string{"hubfull"},
			wantRender: 1,
		},
		{
			name:   "image the chart renders with no tag",
			file:   renderedFixture(`{image: "example.com/op/bare:latest", blockedBy: "https://example.com/1"}`),
			images: []string{"bare"},
		},
		{
			name:   "blockedBy items are not probed",
			file:   renderedFixture(blockedItem),
			images: []string{"blocked", "pinned"},
		},
		{
			name: "path that pins nothing",
			file: renderedFixture(appItem, `{image: "example.com/op/sidecar:1.0.0", pins: [{tag: sidecar.version}]}`,
				agentItem, blockedItem),
			images:     baseImages,
			wantRender: 1,
			wantMsgs: []string{
				`image "example.com/op/sidecar:1.0.0" with pin tag sidecar.version: writing probe digest ` +
					sidecarProbe + " does not render the image at that digest",
				`image "example.com/op/sidecar:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[sidecar].image ` +
					`still renders "example.com/op/sidecar:1.0.0" after writing a probe digest through each of its pins`,
			},
		},
		{
			name: "pin form the chart does not accept",
			file: renderedFixture(appItem, `{image: "example.com/op/sidecar:1.0.0", pins: [{reference: sidecar.tag}]}`,
				agentItem, blockedItem),
			images:     baseImages,
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" with pin reference sidecar.tag: writing probe ` +
				`digest ` + sidecarProbe + " does not render the image at that digest",
				`image "example.com/op/sidecar:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[sidecar].image renders ` +
					`"example.com/op/sidecar:example.com/op/sidecar@` + sidecarProbe + `" after writing a probe digest ` +
					`through each of its pins, not one of their digests. Check the path and form of each pin`,
				`the pins written: image "example.com/op/app:1.0.0" with pin reference app.image`},
			wantOnce: "the pins written: ",
		},
		{
			name:       "reference form on a value that holds the tag of a short name",
			file:       renderedFixture(`{image: "busybox:1.36", pins: [{reference: hub.tag}]}`),
			images:     []string{"hub"},
			wantRender: 1,
			wantMsgs: []string{`image "busybox:1.36" with pin reference hub.tag: writing probe digest ` +
				probeDigest("busybox:1.36", 0) + " renders busybox:busybox@" + probeDigest("busybox:1.36", 0) +
				" at apps/v1 Deployment:spec.template.spec.containers[hub].image, a reference the form does not give"},
		},
		{
			name:       "clearTag path the chart does not read",
			file:       renderedFixture(`{image: "example.com/op/agent:1.0.0", pins: [{digest: agent.digest, clearTag: agent.version}]}`),
			images:     []string{"agent"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/agent:1.0.0" with pin digest agent.digest and clearTag ` +
				`agent.version: writing probe digest ` + agentProbe + " renders example.com/op/agent:1.0.0@"},
		},
		{
			name:       "image at its probe digest that another value still renders by tag",
			file:       renderedFixture(sidecarItem),
			images:     []string{"sidecar", "fixed"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[fixed].image ` +
				`still renders "example.com/op/sidecar:1.0.0" after writing a probe digest through each of its pins`},
		},
		{
			name:       "clearTag that also clears the tag of another image",
			file:       renderedFixture(agentItem, `{image: "example.com/op/helper:1.0.0", blockedBy: "https://example.com/1"}`),
			images:     []string{"agent", "helper"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/helper:1.0.0" at apps/v1 Deployment:spec.template.spec.containers[helper].image, ` +
				`which no pin writes, renders "example.com/op/helper:" after writing the probe digests. One of the ` +
				`pins also sets it`,
				`the pins written: image "example.com/op/agent:1.0.0" with pin digest agent.digest and clearTag agent.tag`},
		},
		{
			name:       "many changed values reported up to the cap, with the pins named once",
			file:       renderedFixture(append([]string{appItem}, manyItems...)...),
			images:     append([]string{"app"}, manyImages...),
			probeOut:   "apiVersion: apps/v1\nkind: Deployment\nspec: {}\n",
			wantRender: 1,
			wantMsgs: []string{"which no pin writes, renders no image after writing the probe digests",
				"does not render the image at that digest", "and 7 more"},
			wantOnce: "the pins written: ",
		},
		{
			name: "probe digest lands on a value of another image",
			file: renderedFixture(`{image: "example.com/op/x:1.0.0", pins: [{tag: global.tag}]}`,
				`{image: "example.com/op/y:1.0.0", blockedBy: "https://example.com/1"}`),
			images:     []string{"x", "y"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/x:1.0.0" with pin tag global.tag: writing probe digest ` +
				probeDigest("example.com/op/x:1.0.0", 0) + " renders example.com/op/y:1.0.0@" +
				probeDigest("example.com/op/x:1.0.0", 0) + ` at apps/v1 Deployment:spec.template.spec.containers[y].image, ` +
				`which held image "example.com/op/y:1.0.0" in the default render`},
		},
		{
			name:       "digest form on a chart that drops the tag",
			file:       renderedFixture(`{image: "example.com/op/dropper:1.0.0", pins: [{digest: dropper.digest}]}`),
			images:     []string{"dropper"},
			wantRender: 1,
		},
		{
			name:       "tag form on a chart that prefixes the tag",
			file:       renderedFixture(`{image: "example.com/op/vtag:v1.0.0", pins: [{tag: vtag.tag}]}`),
			images:     []string{"vtag"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/vtag:v1.0.0" with pin tag vtag.tag: writing probe digest ` +
				probeDigest("example.com/op/vtag:v1.0.0", 0) + " renders example.com/op/vtag:vv1.0.0@" +
				probeDigest("example.com/op/vtag:v1.0.0", 0) + " at apps/v1 Deployment:spec.template.spec.containers[vtag].image, " +
				"a reference the form does not give"},
		},
		{
			name:       "chart does not render with the probe values",
			file:       renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images:     baseImages,
			probeErr:   stderrors.New("template: values do not render"),
			wantRender: 1,
			wantMsgs: []string{"the chart does not render with a probe digest written to each pin path: template: " +
				`values do not render. Check the path and form of each pin: image "example.com/op/app:1.0.0" with pin ` +
				`reference app.image; image "example.com/op/sidecar:1.0.0" with pin tag sidecar.tag; image ` +
				`"example.com/op/agent:1.0.0" with pin digest agent.digest and clearTag agent.tag`},
		},
		{
			name:       "probe render that is not YAML",
			file:       renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images:     baseImages,
			probeOut:   ":\n  - [\n",
			wantRender: 1,
			wantMsgs:   []string{"read images of the render with probe digests"},
		},
		{
			name:       "probe render with a YAML alias",
			file:       renderedFixture(appItem),
			images:     []string{"app"},
			probeOut:   "kind: ConfigMap\ndata:\n  a: &a x\n  image: *a\n",
			wantRender: 1,
			wantMsgs: []string{"read images of the render with probe digests",
				"image sites are not read from a document with an image key and an alias"},
		},
		{
			name:       "images a container passes in a flag and an env entry that change",
			file:       renderedFixture(appItem, blockedItem),
			images:     []string{"app"},
			extra:      blockedPod("one", "1.0.0"),
			probeOut:   pinnedApp + blockedPod("one", "2.0.0"),
			wantRender: 1,
			wantMsgs: []string{`at v1 Pod one:spec.containers[test].args[--helper], which no pin writes, renders ` +
				`"example.com/op/blocked:2.0.0"`, `at v1 Pod one:spec.containers[test].env[HELPER], which no pin writes, renders ` +
				`"example.com/op/blocked:2.0.0"`},
		},
		{
			name:       "object the chart names differently in each render",
			file:       renderedFixture(appItem, blockedItem),
			images:     []string{"app"},
			extra:      blockedPod("one", "1.0.0"),
			probeOut:   pinnedApp + blockedPod("two", "1.0.0"),
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/blocked:1.0.0" at v1 Pod one:spec.containers[test].image, which ` +
				`no pin writes, renders no image`, "check that the site is the same in every render of the chart"},
		},
		{
			name:       "incomplete list",
			file:       renderedFixture(appItem, sidecarItem, agentItem),
			images:     baseImages,
			wantRender: 1,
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
		{
			name:   "short name with no tag is checked",
			file:   renderedFixture(blockedItem),
			images: []string{"shortbare", "blocked"},
			wantMsgs: []string{`the chart renders image "busybox", which the list does not name. ` +
				`Add an item for "busybox:latest"`},
		},
		{
			name:   "short name with no tag has an item at latest",
			file:   renderedFixture(blockedItem, `{image: "busybox:latest", blockedBy: "https://example.com/1"}`),
			images: []string{"shortbare", "blocked"},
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
			name: "every mismatch in one error",
			file: renderedFixture(appItem, `{image: "example.com/op/sidecar:1.0.0", pins: [{tag: sidecar.version}]}`,
				blockedItem, `{image: "example.com/op/gone:1.0.0", pins: [{tag: gone.tag}]}`),
			images:     baseImages,
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/gone:1.0.0" is listed but the chart does not render it`,
				`the chart renders image "example.com/op/agent:1.0.0", which the list does not name`,
				`image "example.com/op/sidecar:1.0.0" with pin tag sidecar.version: writing probe digest ` +
					sidecarProbe + " does not render the image at that digest"},
		},
		{
			name: "stale item",
			file: renderedFixture(appItem, sidecarItem, agentItem, blockedItem,
				`{image: "example.com/op/gone:1.0.0", pins: [{tag: gone.tag}]}`),
			images:     baseImages,
			wantRender: 1,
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
			chart := &fakeChart{images: tt.images, unnamed: tt.unnamed, sameName: tt.sameName, extra: tt.extra,
				probeErr: tt.probeErr, probeOut: tt.probeOut}
			_, err := verifyRenderedPins(context.Background(), root, helmOp(), chart, chart.defaultRender(t))
			if len(tt.wantMsgs) == 0 {
				if err != nil {
					t.Fatalf("verifyRenderedPins() error = %v", err)
				}
			} else {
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
				if tt.wantNot != "" && strings.Contains(err.Error(), tt.wantNot) {
					t.Errorf("error = %q, want it not to contain %q", err, tt.wantNot)
				}
			}
			if len(chart.inputs) != tt.wantRender {
				t.Fatalf("renders = %d, want %d", len(chart.inputs), tt.wantRender)
			}
			if tt.wantProbe != nil && !reflect.DeepEqual(chart.inputs[0].Values, tt.wantProbe) {
				t.Errorf("values of the probe render = %v, want %v", chart.inputs[0].Values, tt.wantProbe)
			}
		})
	}
}

// TestProbeProblemsOfTwoItems probes two items of one image, each behind its
// own gate, against a chart that reads logger.a.tag and logger.b.tag.
func TestProbeProblemsOfTwoItems(t *testing.T) {
	const image = "example.com/op/logger:1.0.0"
	tag := func(p string) *bom.ImagePin { return &bom.ImagePin{Tag: &p} }
	tests := []struct {
		name          string
		first, second *bom.ImagePin
		images        []string
		want          []string // a substring of each problem
	}{
		{name: "the second with a pin the chart does not read", first: tag("logger.a.tag"), second: tag("logger.c.tag"),
			images: []string{"logger1", "logger2"},
			want: []string{`with pin tag logger.c.tag: writing probe digest ` + probeDigest(image, 1) + ` does not render`,
				`containers[logger2].image still renders "` + image + `"`}},
		{name: "sharing a pin", first: tag("logger.a.tag"), second: tag("logger.a.tag"), images: []string{"logger1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart := &fakeChart{images: tt.images}
			first, second := "a.enabled", "b.enabled"
			got, err := probeProblems(context.Background(), declaredTree(t, ""), helmOp(), chart, []bom.PinnableImage{
				{Image: image, Pins: []*bom.ImagePin{tt.first}, EnabledBy: &first},
				{Image: image, Pins: []*bom.ImagePin{tt.second}, EnabledBy: &second},
			}, chart.defaultRender(t), "")
			if err != nil {
				t.Fatalf("probeProblems() error = %v", err)
			}
			if !slices.EqualFunc(got, tt.want, strings.Contains) {
				t.Errorf("problems = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVerifyRenderedPinsGated(t *testing.T) {
	const (
		cache = "cache.enabled"
		web   = "web.enabled"

		gatedSidecar = `{image: "example.com/op/sidecar:1.0.0", enabledBy: cache.enabled, pins: [{tag: sidecar.tag}]}`
		gatedBlocked = `{image: "example.com/op/blocked:1.0.0", enabledBy: cache.enabled, blockedBy: "https://example.com/1"}`
		loggerA      = `{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}]`
		loggerB      = `{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.b.tag}]`
		webAgent     = `{image: "example.com/op/agent:1.0.0", enabledBy: web.enabled, pins: [{digest: agent.digest}]}`
	)
	tests := []struct {
		name       string
		items      []string
		images     []string
		gated      map[string][]string
		on         []string // gates on by default in the chart or by values
		values     string   // values.yaml of op
		extra      string   // YAML every render appends
		probeErr   error
		probeOut   string
		wantImages []string
		wantValues []map[string]any // inline values of each render the check makes
		wantMsgs   []string
		wantNot    string
	}{
		{
			name:       "gate that adds a pinned item and an image pinned by digest",
			items:      []string{appItem, gatedSidecar},
			images:     []string{"app"},
			gated:      map[string][]string{cache: {"sidecar", "pinned"}},
			wantImages: []string{"example.com/op/app:1.0.0", fakePinnedImage, "example.com/op/sidecar:1.0.0"},
			wantValues: []map[string]any{
				{"app": map[string]any{"image": "example.com/op/app@" + probeDigest("example.com/op/app:1.0.0", 0)}},
				{"cache": map[string]any{"enabled": true}},
				{"cache": map[string]any{"enabled": true},
					"app":     map[string]any{"image": "example.com/op/app@" + probeDigest("example.com/op/app:1.0.0", 0)},
					"sidecar": map[string]any{"tag": "1.0.0@" + probeDigest("example.com/op/sidecar:1.0.0", 0)}},
			},
		},
		{
			name:   "two gates, each rendered alone",
			items:  []string{webAgent, gatedBlocked},
			images: []string{"digestonly"},
			gated:  map[string][]string{cache: {"blocked"}, web: {"agent"}},
			wantImages: []string{"example.com/op/blocked:1.0.0", "example.com/op/digestonly@sha256:" + strings.Repeat("b", 64),
				"example.com/op/agent:1.0.0", "example.com/op/digestonly@sha256:" + strings.Repeat("b", 64)},
		},
		{
			name:     "gate that does not add the image",
			items:    []string{appItem, gatedSidecar},
			images:   []string{"app"},
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" is listed but the chart does not render it with cache.enabled on`},
		},
		{
			name:   "image the gate adds that the list does not name",
			items:  []string{appItem, gatedSidecar},
			images: []string{"app"},
			gated:  map[string][]string{cache: {"sidecar", "blocked"}},
			wantMsgs: []string{`the chart renders image "example.com/op/blocked:1.0.0" with cache.enabled on, which no item ` +
				`with enabledBy cache.enabled names. Add one for "example.com/op/blocked:1.0.0"`},
		},
		{
			name:   "image two gates add, listed behind one",
			items:  []string{gatedSidecar, webAgent},
			images: []string{"digestonly"},
			gated:  map[string][]string{cache: {"sidecar"}, web: {"agent", "sidecar"}},
			wantMsgs: []string{`the chart renders image "example.com/op/sidecar:1.0.0" with web.enabled on, which no item ` +
				`with enabledBy web.enabled names. Add one for "example.com/op/sidecar:1.0.0"`},
		},
		{
			name:   "gate that adds the image of an ungated item where its pin does not reach",
			items:  []string{sidecarItem, gatedBlocked},
			images: []string{"sidecar"},
			gated:  map[string][]string{cache: {"blocked", "fixed"}},
			wantMsgs: []string{`probe with cache.enabled on: image "example.com/op/sidecar:1.0.0" at `,
				"digest through each of its pins. Add a pin for the value that renders it there, in an item for the image " +
					"with enabledBy cache.enabled, or give that item a blockedBy URL"},
		},
		{
			name:   "image the chart also renders with the gate off",
			items:  []string{appItem, gatedSidecar},
			images: []string{"app", "sidecar"},
			gated:  map[string][]string{cache: {}},
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" has enabledBy cache.enabled, but the chart also renders ` +
				"it with that value off", "recipes/components/op/values.yaml does not set it, set it there"},
			wantNot: "does not name",
		},
		{
			name:   "gate the values turn on",
			items:  []string{appItem, gatedSidecar},
			images: []string{"app"},
			gated:  map[string][]string{cache: {"sidecar"}},
			on:     []string{cache},
			values: "cache: {enabled: true}\n",
			wantValues: []map[string]any{
				{"app": map[string]any{"image": "example.com/op/app@" + probeDigest("example.com/op/app:1.0.0", 0)},
					"sidecar": map[string]any{"tag": "1.0.0@" + probeDigest("example.com/op/sidecar:1.0.0", 0)}},
				{"cache": map[string]any{"enabled": false}},
			},
		},
		{
			name:     "gate the values turn on that does not turn the image off",
			items:    []string{appItem, gatedSidecar},
			images:   []string{"app", "sidecar"},
			values:   "cache: {enabled: true}\n",
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" has enabledBy cache.enabled, but the chart also renders`},
			wantNot:  "set it there",
		},
		{
			name:     "gate the values turn on whose image the chart does not render",
			items:    []string{appItem, gatedSidecar},
			images:   []string{"app"},
			values:   "cache: {enabled: true}\n",
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" is listed but the chart does not render it. `},
		},
		{
			name:   "image with an item for no gate and one for a gate the values turn on",
			items:  []string{loggerB + "}", loggerA + ", enabledBy: web.enabled}"},
			images: []string{"logger2"},
			gated:  map[string][]string{web: {"logger1"}},
			on:     []string{web},
			values: "web: {enabled: true}\n",
		},
		{
			name: "image a gate the values turn on renders at a place no value pins",
			items: []string{loggerB + "}",
				`{image: "example.com/op/logger:1.0.0", enabledBy: web.enabled, blockedBy: "https://example.com/1"}`},
			images: []string{"logger2"},
			gated:  map[string][]string{web: {"logger1"}},
			on:     []string{web},
			values: "web: {enabled: true}\n",
		},
		{
			name: "image no value pins at the defaults and a gated pin sets",
			items: []string{`{image: "example.com/op/logger:1.0.0", blockedBy: "https://example.com/1"}`,
				loggerA + ", enabledBy: cache.enabled}"},
			images:     []string{"logger2"},
			gated:      map[string][]string{cache: {"logger1"}},
			wantImages: []string{"example.com/op/logger:1.0.0"},
		},
		{
			name: "ungated pin that also sets a gated image",
			items: []string{`{image: "example.com/op/x:1.0.0", pins: [{tag: global.tag}]}`,
				`{image: "example.com/op/y:1.0.0", enabledBy: cache.enabled, blockedBy: "https://example.com/1"}`},
			images: []string{"x"},
			gated:  map[string][]string{cache: {"y"}},
			wantMsgs: []string{`which held image "example.com/op/y:1.0.0" in the render with cache.enabled on. ` +
				"The path sets that image"},
		},
		{
			name: "gate that turns off one place of an image with a pin for each",
			items: []string{`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.b.tag}]}`,
				gatedBlocked},
			images:     []string{"logger1", "logger2"},
			gated:      map[string][]string{cache: {"-logger2", "blocked"}},
			wantImages: []string{"example.com/op/blocked:1.0.0", "example.com/op/logger:1.0.0"},
		},
		{
			name:       "image with an item for each of two gates",
			items:      []string{loggerA + ", enabledBy: cache.enabled}", loggerB + ", enabledBy: web.enabled}"},
			gated:      map[string][]string{cache: {"logger1"}, web: {"logger2"}},
			wantImages: []string{"example.com/op/logger:1.0.0", "example.com/op/logger:1.0.0"},
		},
		{
			name:       "image with an item for no gate and one for a gate",
			items:      []string{loggerB + "}", loggerA + ", enabledBy: cache.enabled}"},
			images:     []string{"logger2"},
			gated:      map[string][]string{cache: {"logger1"}},
			wantImages: []string{"example.com/op/logger:1.0.0"},
		},
		{
			name:       "image with an item for a gate the values turn on and one for a gate they leave off",
			items:      []string{loggerA + ", enabledBy: web.enabled}", loggerB + ", enabledBy: cache.enabled}"},
			gated:      map[string][]string{cache: {"logger2"}, web: {"logger1"}},
			on:         []string{web},
			values:     "web: {enabled: true}\n",
			wantImages: []string{"example.com/op/logger:1.0.0"},
		},
		{
			name: "image a gate renders at a place no value pins",
			items: []string{loggerB + "}",
				`{image: "example.com/op/logger:1.0.0", enabledBy: cache.enabled, blockedBy: "https://example.com/1"}`},
			images:     []string{"logger2"},
			gated:      map[string][]string{cache: {"logger1"}},
			wantImages: []string{"example.com/op/logger:1.0.0"},
		},
		{
			name: "pin of a gated item, shared with an ungated one, whose place the gate turns off",
			items: []string{`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.b.tag}]}`,
				loggerB + ", enabledBy: cache.enabled}"},
			images: []string{"logger1", "logger2"},
			gated:  map[string][]string{cache: {"-logger2"}},
			wantMsgs: []string{`image "example.com/op/logger:1.0.0" with pin tag logger.b.tag: writing probe digest ` +
				probeDigest("example.com/op/logger:1.0.0", 0) + " does not render the image at that digest"},
		},
		{
			name:   "ungated pin that fails is reported once, beside an image the gate adds",
			items:  []string{`{image: "example.com/op/app:1.0.0", pins: [{reference: app.typo}]}`, gatedSidecar},
			images: []string{"app"},
			gated:  map[string][]string{cache: {"sidecar", "blocked"}},
			wantValues: []map[string]any{
				{"app": map[string]any{"typo": "example.com/op/app@" + probeDigest("example.com/op/app:1.0.0", 0)}},
				{"cache": map[string]any{"enabled": true}},
			},
			wantMsgs: []string{"with pin reference app.typo", `renders image "example.com/op/blocked:1.0.0" with cache.enabled on`},
		},
		{
			name:  "gate that adds a reference that does not parse",
			items: []string{gatedBlocked}, images: []string{"digestonly"},
			gated: map[string][]string{cache: {"blocked", "broken"}},
			wantMsgs: []string{`the chart renders "example.com/op/broken:" with cache.enabled on, which is not a valid image ` +
				"reference"},
		},
		{
			name:  "render with the gate on that is not YAML",
			items: []string{gatedBlocked}, images: []string{"digestonly"},
			probeOut: "a: [",
			wantMsgs: []string{`component "op" chart version 1.0.0: read images of the render with cache.enabled on`},
		},
		{
			name:  "render with the gate on whose sites cannot be read",
			items: []string{gatedSidecar}, images: []string{"digestonly"},
			gated:    map[string][]string{cache: {"sidecar"}},
			extra:    "kind: ConfigMap\ndata:\n  a: &a x\n  image: *a\n",
			wantMsgs: []string{"read image sites of the render with cache.enabled on"},
		},
		{
			name:  "chart that does not render with the gate off",
			items: []string{gatedBlocked}, images: []string{"digestonly"},
			gated: map[string][]string{cache: {"blocked"}}, on: []string{cache},
			values:   "cache: {enabled: true}\n",
			probeErr: stderrors.New("boom"),
			wantMsgs: []string{`component "op": chart version 1.0.0 does not render with cache.enabled off`},
		},
		{
			name:  "chart that does not render with either gate on, beside an unlisted image",
			items: []string{gatedSidecar, webAgent}, images: []string{"app"},
			probeErr: stderrors.New("boom"),
			wantMsgs: []string{`the chart renders image "example.com/op/app:1.0.0", which the list does not name`,
				`component "op": chart version 1.0.0 does not render with cache.enabled on, the enabledBy of ` +
					"example.com/op/sidecar:1.0.0 in recipes/components/op/images.yaml: boom",
				"does not render with web.enabled on"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeRecipeTree(t, map[string]string{"components/op/images.yaml": renderedFixture(tt.items...),
				"components/op/values.yaml": tt.values})
			chart := &fakeChart{images: tt.images, gated: tt.gated, on: tt.on, extra: tt.extra, probeErr: tt.probeErr,
				probeOut: tt.probeOut}
			images, err := verifyRenderedPins(context.Background(), root, helmOp(), chart, chart.defaultRender(t))
			if len(tt.wantMsgs) == 0 && err != nil {
				t.Fatalf("verifyRenderedPins() error = %v", err)
			}
			for _, msg := range tt.wantMsgs {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, msg)
			}
			if tt.wantNot != "" && err != nil && strings.Contains(err.Error(), tt.wantNot) {
				t.Errorf("error = %q, want it not to contain %q", err, tt.wantNot)
			}
			if !slices.Equal(images, tt.wantImages) {
				t.Errorf("images = %q, want %q", images, tt.wantImages)
			}
			if tt.wantValues != nil {
				var got []map[string]any
				for _, in := range chart.inputs {
					got = append(got, in.Values)
				}
				if !reflect.DeepEqual(got, tt.wantValues) {
					t.Errorf("inline values of the renders = %v, want %v", got, tt.wantValues)
				}
			}
		})
	}
}

func TestPlacedImagesPairsBySiteAndOrder(t *testing.T) {
	before := map[string]bom.ImageSite{"d:a": {Images: []string{"x:1"}}, "d:b": {Images: []string{"y:1", "z:1"}}}
	after := map[string]bom.ImageSite{"d:b": {Images: []string{"y:2"}}, "d:c": {Images: []string{"w:1"}}}
	want := []placedImage{
		{at: "d:a", before: "x:1"},
		{at: "d:b (image 1 of 2)", before: "y:1", after: "y:2"},
		{at: "d:b (image 2 of 2)", before: "z:1"},
		{at: "d:c", after: "w:1"},
	}
	if got := placedImages(before, after); !slices.Equal(got, want) {
		t.Errorf("placedImages() = %+v, want %+v", got, want)
	}
}

func TestAmbiguousPinsReportsOutermostList(t *testing.T) {
	a, b := "example.com/a:1", "example.com/b:1"
	pinned := map[string]string{parseRenderedRef(a).normalized: a, parseRenderedRef(b).normalized: b}
	lists := []string{"d:outer", "d:outer[0].inner"}
	sites := map[string]bom.ImageSite{
		"d:outer[0].inner[0].image": {Images: []string{a}, Lists: lists},
		"d:outer[0].inner[1].image": {Images: []string{b}, Lists: lists},
	}
	var got []string
	ambiguousPins(pinned, sites, func(format string, args ...any) {
		got = append(got, fmt.Sprintf(format, args...))
	})
	if len(got) != 1 || !strings.Contains(got[0], "placed by position in d:outer, so") {
		t.Errorf("problems = %q, want one naming d:outer", got)
	}
}

func TestVerifyRenderedPinsErrors(t *testing.T) {
	chart := &fakeChart{images: baseImages}
	render := chart.defaultRender(t)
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
			_, err := verifyRenderedPins(context.Background(), declaredTree(t, tt.file), tt.c, chart, tt.render)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestVerifyRenderedPinsProbeRenderStops(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	timedOut := errors.New(errors.ErrCodeTimeout, "helm template timed out")
	stopped := errors.New(errors.ErrCodeCanceled, "helm template canceled")
	ungated := []string{appItem, sidecarItem, agentItem, blockedItem}
	gated := append(slices.Clone(ungated), `{image: "example.com/op/x:1.0.0", enabledBy: x.enabled, pins: [{tag: global.tag}]}`)
	tests := []struct {
		name        string
		ctx         context.Context
		items       []string
		probeErr    error
		spared      int
		wantCode    errors.ErrorCode
		wantRenders int
	}{
		{"probe render times out", context.Background(), ungated, timedOut, 0, errors.ErrCodeTimeout, 1},
		{"probe render canceled", context.Background(), ungated, stopped, 0, errors.ErrCodeCanceled, 1},
		{"context canceled", canceled, ungated, nil, 0, errors.ErrCodeCanceled, 1},
		{"render with a gate on times out", context.Background(), gated, timedOut, 1, errors.ErrCodeTimeout, 2},
		{"probe render with a gate on times out", context.Background(), gated, timedOut, 2, errors.ErrCodeTimeout, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart := &fakeChart{images: baseImages, gated: map[string][]string{"x.enabled": {"x"}}, probeErr: tt.probeErr,
				spared: tt.spared}
			_, err := verifyRenderedPins(tt.ctx, declaredTree(t, renderedFixture(tt.items...)), helmOp(), chart,
				chart.defaultRender(t))
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if len(chart.inputs) != tt.wantRenders {
				t.Errorf("renders = %d, want %d", len(chart.inputs), tt.wantRenders)
			}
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
		defaultErr  error    // error of the default render
		wantImages  []string // nil when the survey fails
		wantMsg     string
		wantRenders int
	}{
		{
			name: "entry with rendered only adds no images", file: complete, wantRenders: 2,
			wantImages: []string{"busybox:1.36", "example.com/op/agent:1.0.0", "example.com/op/app:1.0.0",
				"example.com/op/blocked:1.0.0", fakePinnedImage, "example.com/op/sidecar:1.0.0"},
		},
		{
			name: "mismatched list fails the survey", file: incomplete, wantRenders: 2,
			wantMsg: `the chart renders image "example.com/op/blocked:1.0.0", which the list does not name`,
		},
		{name: "skip-helm does not run the check", file: incomplete, skipHelm: true, wantImages: []string{}},
		{name: "failed default render does not run the check", file: incomplete,
			defaultErr: stderrors.New("chart not found"), wantRenders: 1, wantImages: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart := &fakeChart{images: images, defaultErr: tt.defaultErr}
			res, err := surveyComponent(context.Background(), declaredTree(t, tt.file), helmOp(), chart, tt.skipHelm, catalogDriverTargets{})
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
			} else if err != nil {
				t.Fatalf("surveyComponent() error = %v", err)
			}
			if tt.wantImages != nil && !slices.Equal(res.Images, tt.wantImages) {
				t.Errorf("images = %v, want %v", res.Images, tt.wantImages)
			}
			if tt.defaultErr != nil && len(res.Warnings) == 0 {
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
	if len(chart.inputs) != 2 {
		t.Fatalf("renders = %d, want the default render and the probe render", len(chart.inputs))
	}
	for _, in := range chart.inputs {
		if in.Version != "2.0.0" {
			t.Errorf("rendered version %q, want the variant version 2.0.0", in.Version)
		}
	}

	root = declaredTree(t, renderedVersions(complete, incomplete))
	_, err := surveyVariant(context.Background(), root, variant, helmOp(), &fakeChart{images: baseImages}, false,
		catalogDriverTargets{})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
		`component "op" chart https://charts.example.com op@2.0.0: the rendered list`)
}
