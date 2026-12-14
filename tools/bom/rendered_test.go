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
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm"
)

var fakePinnedImage = "example.com/op/pinned:1.0.0@sha256:" + strings.Repeat("a", 64)

// fakeChart renders one Deployment container per name in images, reading
// the values a chart would:
//   - app, app2 and app3 read app.image, app2.image and app3.image as the
//     whole reference.
//   - appside renders the app image, reading appside.tag.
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
// extra holds YAML documents the render appends. A render without values
// returns defaultErr when it is set. The first render with values returns
// probeErr when it is set, and otherwise probeOut when that is set. Each later
// render with values returns aloneErr when it is set.
type fakeChart struct {
	images     []string
	extra      string
	defaultErr error
	probeErr   error
	probeOut   string
	aloneErr   error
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
	later := slices.ContainsFunc(f.inputs, func(prev helm.ChartInput) bool { return prev.Values != nil })
	f.inputs = append(f.inputs, in)
	switch {
	case in.Values == nil && f.defaultErr != nil:
		return nil, f.defaultErr
	case in.Values != nil && later && f.aloneErr != nil:
		return nil, f.aloneErr
	case in.Values != nil && !later && f.probeErr != nil:
		return nil, f.probeErr
	case in.Values != nil && !later && f.probeOut != "":
		return []byte(f.probeOut), nil
	}
	value := func(valuePath, def string) string {
		if v, ok := pkgcomponent.GetValueByPath(in.Values, valuePath); ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return def
	}
	var b strings.Builder
	b.WriteString("apiVersion: apps/v1\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n")
	for _, name := range f.images {
		image := "example.com/op/" + name + ":1.0.0"
		switch name {
		case "app", "app2", "app3":
			image = value(name+".image", image)
		case "appside":
			image = "example.com/op/app:" + value("appside.tag", "1.0.0")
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
	appProbe := probeDigest("example.com/op/app:1.0.0", 0)
	sidecarProbe := probeDigest("example.com/op/sidecar:1.0.0", 0)
	agentProbe := probeDigest("example.com/op/agent:1.0.0", 0)
	loggerProbe0 := probeDigest("example.com/op/logger:1.0.0", 0)
	loggerProbe1 := probeDigest("example.com/op/logger:1.0.0", 1)
	app2Probe := probeDigest("example.com/op/app2:1.0.0", 0)
	appSideProbe := probeDigest("example.com/op/app:1.0.0", 1)
	app2Item := `{image: "example.com/op/app2:1.0.0", pins: [{reference: app2.image}]}`
	appValues := map[string]any{"app": map[string]any{"image": "example.com/op/app@" + appProbe}}
	app2Values := map[string]any{"app2": map[string]any{"image": "example.com/op/app2@" + app2Probe}}
	tests := []struct {
		name       string
		file       string // images.yaml of op, none when empty
		images     []string
		extra      string           // YAML documents the render appends
		probeErr   error            // error of the probe render
		probeOut   string           // output of the probe render, the chart's when empty
		aloneErr   error            // error of each render of one item
		wantMsgs   []string         // substrings of the error, none when it passes
		wantOnce   string           // a substring the error contains exactly once
		wantProbes []map[string]any // values of each probe render in order, unchecked when nil
		wantRender int              // renders the check makes
	}{
		{
			name:   "complete list with each pin form and a blockedBy item",
			file:   renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images: baseImages,
			wantProbes: []map[string]any{{
				"app":     map[string]any{"image": "example.com/op/app@" + appProbe},
				"sidecar": map[string]any{"tag": "1.0.0@" + sidecarProbe},
				"agent":   map[string]any{"digest": agentProbe, "tag": ""},
			}},
			wantRender: 1,
		},
		{
			name:       "digest form that keeps the tag",
			file:       renderedFixture(`{image: "example.com/op/agent:1.0.0", pins: [{digest: agent.digest}]}`),
			images:     []string{"agent"},
			wantProbes: []map[string]any{{"agent": map[string]any{"digest": agentProbe}}},
			wantRender: 1,
		},
		{
			name:   "one image at two values paths, each pinned",
			file:   renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.b.tag}]}`),
			images: []string{"logger1", "logger2"},
			wantProbes: []map[string]any{{"logger": map[string]any{
				"a": map[string]any{"tag": "1.0.0@" + loggerProbe0},
				"b": map[string]any{"tag": "1.0.0@" + loggerProbe1},
			}}},
			wantRender: 1,
		},
		{
			name:       "one image at two values paths, one pinned",
			file:       renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}]}`),
			images:     []string{"logger1", "logger2"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/logger:1.0.0" still renders by tag after writing a probe ` +
				`digest through each of its pins. Add a pin for every value that renders it`},
		},
		{
			name:       "second pin of an item that pins nothing",
			file:       renderedFixture(`{image: "example.com/op/logger:1.0.0", pins: [{tag: logger.a.tag}, {tag: logger.c.tag}]}`),
			images:     []string{"logger1", "logger2"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/logger:1.0.0" with pin tag logger.c.tag: writing probe digest ` +
				loggerProbe1 + " does not render the image at that digest",
				`image "example.com/op/logger:1.0.0" still renders by tag`},
			wantOnce: "does not render the image at that digest",
		},
		// A reference pin writes its own repository, so swapped reference paths
		// pass the render that writes every pin. Each item with a reference pin
		// is then rendered alone.
		{
			name:       "two reference items with correct paths",
			file:       renderedFixture(appItem, app2Item),
			images:     []string{"app", "app2"},
			wantRender: 3,
			wantProbes: []map[string]any{
				{"app": appValues["app"], "app2": app2Values["app2"]},
				appValues,
				app2Values,
			},
		},
		{
			name: "two reference items with swapped paths",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", pins: [{reference: app.image}]}`),
			images:     []string{"app", "app2"},
			wantRender: 3,
			wantMsgs: []string{
				`writing only the pins of image "example.com/op/app:1.0.0" changes image ` +
					`"example.com/op/app2:1.0.0", so a path of one of these pins sets that image: image ` +
					`"example.com/op/app:1.0.0" with pin reference app2.image`,
				`writing only the pins of image "example.com/op/app2:1.0.0" changes image ` +
					`"example.com/op/app:1.0.0", so a path of one of these pins sets that image: image ` +
					`"example.com/op/app2:1.0.0" with pin reference app.image`,
			},
		},
		{
			name: "three reference items with rotated paths",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app2.image}]}`,
				`{image: "example.com/op/app2:1.0.0", pins: [{reference: app3.image}]}`,
				`{image: "example.com/op/app3:1.0.0", pins: [{reference: app.image}]}`),
			images:     []string{"app", "app2", "app3"},
			wantRender: 4,
			wantMsgs: []string{
				`writing only the pins of image "example.com/op/app:1.0.0" changes image "example.com/op/app2:1.0.0"`,
				`writing only the pins of image "example.com/op/app2:1.0.0" changes image "example.com/op/app3:1.0.0"`,
				`writing only the pins of image "example.com/op/app3:1.0.0" changes image "example.com/op/app:1.0.0"`,
			},
		},
		// Within one repository the tag form and the digest form with clearTag
		// also decide which image renders, so items that share a repository
		// are rendered alone too.
		{
			name: "tag form swap within one repository",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{tag: twin2.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{tag: twin1.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 3,
			wantMsgs: []string{
				`writing only the pins of image "example.com/op/twin:1" changes image "example.com/op/twin:2"`,
				`writing only the pins of image "example.com/op/twin:2" changes image "example.com/op/twin:1"`,
			},
		},
		{
			name: "tag form pair within one repository with correct paths",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{tag: twin1.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{tag: twin2.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 3,
		},
		{
			name: "digest with clearTag and reference swapped within one repository",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{reference: twin2.image}]}`,
				`{image: "example.com/op/twin:2", pins: [{digest: twin1.digest, clearTag: twin1.tag}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 3,
			wantMsgs: []string{
				`writing only the pins of image "example.com/op/twin:1" changes image "example.com/op/twin:2"`,
				`writing only the pins of image "example.com/op/twin:2" changes image "example.com/op/twin:1"`,
			},
		},
		{
			name: "digest with clearTag and reference within one repository with correct paths",
			file: renderedFixture(`{image: "example.com/op/twin:1", pins: [{digest: twin1.digest, clearTag: twin1.tag}]}`,
				`{image: "example.com/op/twin:2", pins: [{reference: twin2.image}]}`),
			images:     []string{"twin1", "twin2"},
			wantRender: 3,
		},
		{
			name:       "items of the other forms in different repositories",
			file:       renderedFixture(sidecarItem, agentItem),
			images:     []string{"sidecar", "agent"},
			wantRender: 1,
		},
		{
			name:       "one reference item beside items of the other forms",
			file:       renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images:     baseImages,
			wantRender: 1,
		},
		{
			name: "reference item with a pin of another form, beside a second reference item",
			file: renderedFixture(`{image: "example.com/op/app:1.0.0", pins: [{reference: app.image}, {tag: appside.tag}]}`,
				app2Item),
			images:     []string{"app", "appside", "app2"},
			wantRender: 3,
			wantProbes: []map[string]any{
				{"app": appValues["app"], "appside": map[string]any{"tag": "1.0.0@" + appSideProbe}, "app2": app2Values["app2"]},
				{"app": appValues["app"], "appside": map[string]any{"tag": "1.0.0@" + appSideProbe}},
				app2Values,
			},
		},
		{
			name:       "render of one item that fails",
			file:       renderedFixture(appItem, app2Item),
			images:     []string{"app", "app2"},
			aloneErr:   stderrors.New("template: values do not render"),
			wantRender: 3,
			wantMsgs: []string{
				`the chart does not render after writing only the pins of image "example.com/op/app:1.0.0": ` +
					`template: values do not render. Check the path and form of each pin: image ` +
					`"example.com/op/app:1.0.0" with pin reference app.image`,
				`the chart does not render after writing only the pins of image "example.com/op/app2:1.0.0"`,
			},
		},
		{
			name: "first probe render with a problem makes no further render",
			file: renderedFixture(appItem, app2Item,
				`{image: "example.com/op/sidecar:1.0.0", pins: [{tag: sidecar.version}]}`),
			images:     []string{"app", "app2", "sidecar"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" with pin tag sidecar.version: writing probe ` +
				`digest ` + sidecarProbe + " does not render the image at that digest"},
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
				`image "example.com/op/sidecar:1.0.0" still renders by tag after writing a probe digest`,
			},
		},
		{
			name: "pin form the chart does not accept",
			file: renderedFixture(appItem, `{image: "example.com/op/sidecar:1.0.0", pins: [{reference: sidecar.tag}]}`,
				agentItem, blockedItem),
			images:     baseImages,
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" with pin reference sidecar.tag: writing probe ` +
				`digest ` + sidecarProbe + " does not render the image at that digest"},
		},
		{
			name:       "reference form on a value that holds the tag of a short name",
			file:       renderedFixture(`{image: "busybox:1.36", pins: [{reference: hub.tag}]}`),
			images:     []string{"hub"},
			wantRender: 1,
			wantMsgs: []string{`image "busybox:1.36" with pin reference hub.tag: writing probe digest ` +
				probeDigest("busybox:1.36", 0) + " renders busybox:busybox@" + probeDigest("busybox:1.36", 0) +
				", a tag the form does not give"},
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
			wantMsgs: []string{`image "example.com/op/sidecar:1.0.0" still renders by tag after writing a probe ` +
				`digest through each of its pins`},
		},
		{
			name:       "clearTag that also clears the tag of another image",
			file:       renderedFixture(agentItem, `{image: "example.com/op/helper:1.0.0", blockedBy: "https://example.com/1"}`),
			images:     []string{"agent", "helper"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/helper:1.0.0", which no pin writes, is gone after writing ` +
				`the probe digests. One of these pins also sets it: image "example.com/op/agent:1.0.0" with pin ` +
				`digest agent.digest and clearTag agent.tag`,
				`writing the probe digests renders image "example.com/op/helper:", which the default render does ` +
					`not show. Check the path and form of each pin: image "example.com/op/agent:1.0.0" with pin ` +
					`digest agent.digest and clearTag agent.tag`},
		},
		{
			name: "probe digest lands on a second repository",
			file: renderedFixture(`{image: "example.com/op/x:1.0.0", pins: [{tag: global.tag}]}`,
				`{image: "example.com/op/y:1.0.0", blockedBy: "https://example.com/1"}`),
			images:     []string{"x", "y"},
			wantRender: 1,
			wantMsgs: []string{`image "example.com/op/x:1.0.0" with pin tag global.tag: probe digest ` +
				probeDigest("example.com/op/x:1.0.0", 0) + " also lands on example.com/op/y. Pin with a value only " +
				"this image reads",
				`image "example.com/op/y:1.0.0", which no pin writes, is gone after writing the probe digests`},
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
				probeDigest("example.com/op/vtag:v1.0.0", 0) + ", a tag the form does not give"},
		},
		{
			name:       "chart does not render with the probe values",
			file:       renderedFixture(appItem, sidecarItem, agentItem, blockedItem),
			images:     baseImages,
			probeErr:   stderrors.New("template: values do not render"),
			wantRender: 1,
			wantMsgs: []string{"the chart does not render after writing the probe digests: template: " +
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
			wantMsgs:   []string{"read images of the render after writing the probe digests"},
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
			chart := &fakeChart{images: tt.images, extra: tt.extra, probeErr: tt.probeErr, probeOut: tt.probeOut,
				aloneErr: tt.aloneErr}
			err := verifyRenderedPins(context.Background(), root, helmOp(), chart, chart.defaultRender(t))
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
			}
			if len(chart.inputs) != tt.wantRender {
				t.Fatalf("renders = %d, want %d", len(chart.inputs), tt.wantRender)
			}
			for i, want := range tt.wantProbes {
				if !reflect.DeepEqual(chart.inputs[i].Values, want) {
					t.Errorf("values of probe render %d = %v, want %v", i, chart.inputs[i].Values, want)
				}
			}
		})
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
			err := verifyRenderedPins(context.Background(), declaredTree(t, tt.file), tt.c, chart, tt.render)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestVerifyRenderedPinsProbeRenderStops(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	timedOut := errors.New(errors.ErrCodeTimeout, "helm template timed out")
	stopped := errors.New(errors.ErrCodeCanceled, "helm template canceled")
	oneReference := renderedFixture(appItem, sidecarItem, agentItem, blockedItem)
	twoReference := renderedFixture(appItem, `{image: "example.com/op/app2:1.0.0", pins: [{reference: app2.image}]}`)
	tests := []struct {
		name        string
		ctx         context.Context
		file        string
		images      []string
		probeErr    error
		aloneErr    error
		wantCode    errors.ErrorCode
		wantRenders int
	}{
		{"probe render times out", context.Background(), oneReference, baseImages, timedOut, nil,
			errors.ErrCodeTimeout, 1},
		{"probe render canceled", context.Background(), oneReference, baseImages, stopped, nil,
			errors.ErrCodeCanceled, 1},
		{"context canceled", canceled, oneReference, baseImages, nil, nil, errors.ErrCodeCanceled, 1},
		{"render of one item times out", context.Background(), twoReference, []string{"app", "app2"}, nil, timedOut,
			errors.ErrCodeTimeout, 2},
		{"render of one item canceled", context.Background(), twoReference, []string{"app", "app2"}, nil, stopped,
			errors.ErrCodeCanceled, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart := &fakeChart{images: tt.images, probeErr: tt.probeErr, aloneErr: tt.aloneErr}
			err := verifyRenderedPins(tt.ctx, declaredTree(t, tt.file), helmOp(), chart, chart.defaultRender(t))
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
