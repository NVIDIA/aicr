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

package bom

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const templateRender = `apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      initContainers:
        - name: init
          image: example.com/init:1.0
          env:
            - &initEnv {name: INIT_IMAGE, value: example.com/initc:v2}
      containers:
        - name: operator
          image: example.com/operator:v2.1.0
          args:
            - --reloader=example.com/reloader:v1
            - --base
            - example.com/base:v3
            - --level=1
          env:
            - name: AGENT_IMAGE
              value: example.com/agent:v7
            - name: UNTAGGED_IMAGE
              value: example.com/untagged
            - name: DIGEST_IMAGE
              value: example.com/pinned@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b
            - name: REPO
              value: example.com/ops
            - name: TAG
              value: 1.10
            - name: FROM_SECRET
              valueFrom:
                secretKeyRef: {name: s, key: k}
            - name: EMPTY_AND_FROM
              value: ""
              valueFrom:
                fieldRef: {fieldPath: metadata.name}
            - *initEnv
        - name: sidecar
          image: example.com/sidecar
          env:
            - name: REPO
              value: example.com/side
            - name: TAG
              value: 1.10
        - image: example.com/nameless:v1
          env:
            - name: AGENT_IMAGE
              value: example.com/nameless-agent:v1
---
apiVersion: batch/v1
kind: CronJob
metadata:
  annotations:
    mode: &mode --mode=fast
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: job
              image: &jobImage example.com/job:v1
              command: ["run", "--reloader", "example.com/reloader:v1", "--level", "2"]
              args: [*mode]
              env:
                - name: NO_VALUE
                - name: NULL_VALUE
                  value: null
                - name: NULL_FROM
                  value: example.com/null-from:v1
                  valueFrom: null
                - name: OVERRIDDEN
                  value: example.com/first:v1
                - name: OVERRIDDEN
                  value: example.com/last:v1
            - name: aliased
              image: *jobImage
---
apiVersion: v1
kind: Pod
spec:
  containers:
    - name: job
      image: example.com/job:v2
---
apiVersion: v1
kind: Pod
x-base: &base
  image: example.com/merged:v4
  env:
    - name: MERGED_IMAGE
      value: example.com/merged-env:v1
x-extra: &extra
  args: ["--merged=example.com/merged-arg:v1"]
x-alt: &alt
  image: example.com/alt:v6
spec:
  containers:
    - <<: *base
      name: manager
    - <<: [*base, *extra]
      name: overridden
      image: example.com/explicit:v5
    - <<: [*alt, *base]
      name: first-merge
    - &self
      <<: *self
      name: cyclic
      image: example.com/cyclic:v7
    - name: nulls
      image: null
      args: ["--null-arg", null]
    - name: trailing
      args: ["--trailing"]
    - name: digestonly
      image: example.com/digestonly@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b
    - name: both
      image: example.com/both:v3@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b
`

func TestDeclaredImageResolve(t *testing.T) {
	rc, err := IndexRenderedContainers([]byte(templateRender))
	if err != nil {
		t.Fatalf("IndexRenderedContainers() error = %v", err)
	}
	tests := []struct {
		name     string
		template string
		want     string
		wantErr  string // substring, empty when valid
	}{
		{"no template", "", "lit:1", ""},
		{"env skips a container with no name", `{{env "AGENT_IMAGE"}}`, "example.com/agent:v7", ""},
		{"envOr of a set env", `{{envOr "AGENT_IMAGE" "example.com/fallback:v1"}}`, "example.com/agent:v7", ""},
		{"envOr of an env no container sets", `{{envOr "MISSING" "example.com/fallback:v1"}}`,
			"example.com/fallback:v1", ""},
		{"envOr of an env set by valueFrom", `{{envOr "FROM_SECRET" "example.com/fallback:v1"}}`, "", "does not show"},
		{"envOr with no env name", `{{envOr "" "example.com/fallback:v1"}}`, "", "envOr needs an env name"},
		{"envOr of an env set to two values", `{{envOr "REPO" "example.com/fallback"}}/x:1`, "", "env REPO to 2 values"},
		{"env with a null valueFrom", `{{env "NULL_FROM"}}`, "example.com/null-from:v1", ""},
		{"env equal on every container", `example.com/x:{{env "TAG"}}`, "example.com/x:1.10", ""},
		{"env differing across containers", `{{env "REPO"}}/x:1`, "", "2 values"},
		{"containerEnv", `{{containerEnv "operator" "REPO"}}/x:{{containerEnv "operator" "TAG"}}`, "example.com/ops/x:1.10", ""},
		{"containerEnv of another container", `{{containerEnv "sidecar" "REPO"}}/x:1`, "example.com/side/x:1", ""},
		{"containerEnv from an aliased entry", `{{containerEnv "operator" "INIT_IMAGE"}}`, "example.com/initc:v2", ""},
		{"env unset", `{{env "MISSING"}}`, "", "sets no env MISSING"},
		{"env from valueFrom", `{{env "FROM_SECRET"}}`, "", "does not show"},
		{"env from valueFrom beside an empty value", `{{env "EMPTY_AND_FROM"}}`, "", "does not show"},
		{"env with no value", `{{env "NO_VALUE"}}`, "", "does not show"},
		{"env with a null value", `{{env "NULL_VALUE"}}`, "", "does not show"},
		{"env set twice in one container keeps the last entry", `{{env "OVERRIDDEN"}}`, "example.com/last:v1", ""},
		{"containerEnv with no container name", `{{containerEnv "" "AGENT_IMAGE"}}`, "", "containerEnv needs a container name"},
		{"arg with no flag", `{{arg ""}}`, "", "arg needs a flag"},
		{"arg from an aliased element", `example.com/x:{{arg "--mode"}}`, "example.com/x:fast", ""},
		{"imageTag from a merged mapping", `example.com/x:{{imageTag "manager"}}`, "example.com/x:v4", ""},
		{"containerEnv from a merged mapping", `{{containerEnv "manager" "MERGED_IMAGE"}}`, "example.com/merged-env:v1", ""},
		{"imageTag set beside a merge wins over the merged one", `example.com/x:{{imageTag "overridden"}}`,
			"example.com/x:v5", ""},
		{"arg from the second of two merged mappings", `{{arg "--merged"}}`, "example.com/merged-arg:v1", ""},
		{"imageTag from the earlier of two merged mappings", `example.com/x:{{imageTag "first-merge"}}`,
			"example.com/x:v6", ""},
		{"imageTag of a container that merges itself", `example.com/x:{{imageTag "cyclic"}}`, "example.com/x:v7", ""},
		{"arg whose value is null", `example.com/x:{{arg "--null-arg"}}`, "", `yields "example.com/x:"`},
		{"imageTag of a null image", `example.com/x:{{imageTag "nulls"}}`, "",
			`container nulls image "": invalid reference format`},
		{"env missing from a container that merges itself", `{{containerEnv "cyclic" "MISSING"}}`, "",
			"sets no env MISSING of container cyclic"},
		{"imageTag from an aliased image", `example.com/x:{{imageTag "aliased"}}`, "example.com/x:v1", ""},
		{"arg with equals, matching command", `{{arg "--reloader"}}`, "example.com/reloader:v1", ""},
		{"arg as next element", `{{arg "--base"}}`, "example.com/base:v3", ""},
		{"arg unset", `{{arg "--nope"}}`, "", "sets no flag --nope"},
		{"arg as the last element with no value", `{{arg "--trailing"}}`, "", "sets no flag --trailing"},
		{"arg differing across containers", `example.com/x:{{arg "--level"}}`, "", `flag --level to 2 values ["1" "2"]`},
		{"imageTag", `example.com/initc:{{imageTag "operator"}}`, "example.com/initc:v2.1.0", ""},
		{"imageTag of an init container", `example.com/x:{{imageTag "init"}}`, "example.com/x:1.0", ""},
		{"imageTag of an untagged image", `example.com/x:{{imageTag "sidecar"}}`, "", "has no tag"},
		{"imageTag of an image with only a digest", `example.com/x:{{imageTag "digestonly"}}`, "",
			`container digestonly image "example.com/digestonly@sha256:` +
				`7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b" has no tag`},
		{"imageTag of an image with a tag and a digest", `example.com/x:{{imageTag "both"}}`, "example.com/x:v3", ""},
		{"imageTag differing across containers", `example.com/x:{{imageTag "job"}}`, "",
			`image of container job to 2 values ["v1" "v2"]`},
		{"imageTag of no container", `example.com/x:{{imageTag "nope"}}`, "", "sets no image of container nope"},
		{"untagged result resolves to latest", `{{env "UNTAGGED_IMAGE"}}`, "example.com/untagged:latest", ""},
		{"digest result keeps its digest", `{{env "DIGEST_IMAGE"}}`,
			"example.com/pinned@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b", ""},
		{"invalid result", `{{"Bad:Ref:x"}}`, "", `yields "Bad:Ref:x"`},
		{"unparsable template", `{{env "A"`, "", "parse template"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DeclaredImage{Image: "lit:1", Template: tt.template}.Resolve(rc)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Resolve() error = %v", err)
				}
				if got != tt.want {
					t.Errorf("Resolve() = %q, want %q", got, tt.want)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

func TestDeclaredImageResolveEnvFrom(t *testing.T) {
	const render = `spec:
  containers:
    - name: manager
      image: example.com/manager:v1
      envFrom:
        - configMapRef: {name: settings}
      env:
        - name: TAG
          value: v2
`
	const emptyEnvFrom = `spec:
  containers:
    - name: helper
      image: example.com/helper:v1
      envFrom: []
`
	tests := []struct {
		name     string
		render   string
		template string
		want     string
		wantErr  string // substring, empty when valid
	}{
		{"envOr of an env set beside envFrom", render, `example.com/x:{{envOr "TAG" "v1"}}`, "example.com/x:v2", ""},
		{"envOr of an env envFrom may set", render, `example.com/x:{{envOr "OTHER" "v1"}}`, "",
			"container manager takes env vars from envFrom"},
		{"envOr with an empty envFrom", emptyEnvFrom, `example.com/x:{{envOr "OTHER" "v1"}}`, "example.com/x:v1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc, err := IndexRenderedContainers([]byte(tt.render))
			if err != nil {
				t.Fatalf("IndexRenderedContainers() error = %v", err)
			}
			got, err := DeclaredImage{Image: "lit:1", Template: tt.template}.Resolve(rc)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Resolve() error = %v", err)
				}
				if got != tt.want {
					t.Errorf("Resolve() = %q, want %q", got, tt.want)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

func TestIndexRenderedContainers(t *testing.T) {
	var repeatedMerges strings.Builder
	repeatedMerges.WriteString("m0: &m0 {k: v}\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&repeatedMerges, "m%d: &m%d {<<: [*m%d, *m%d]}\n", i, i, i-1, i-1)
	}
	tests := []struct {
		name    string
		docs    []string
		wantErr bool
	}{
		{"no documents", nil, false},
		{"empty document", []string{""}, false},
		{"documents across inputs", []string{templateRender, "kind: ConfigMap\ndata: {a: b}\n"}, false},
		{"malformed yaml", []string{"a: [b"}, true},
		{"a chain of repeated merges", []string{repeatedMerges.String()}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docs := make([][]byte, 0, len(tt.docs))
			for _, d := range tt.docs {
				docs = append(docs, []byte(d))
			}
			_, err := IndexRenderedContainers(docs...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("IndexRenderedContainers() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestRenderedContainersImages(t *testing.T) {
	const render = `kind: Pod
spec:
  initContainers:
    - {name: setup, image: example.com/setup}
  containers:
    - {name: operator, image: example.com/operator:v2}
    - {name: proxy, image: example.com/proxy:v1}
---
kind: Pod
spec:
  containers:
    - {name: operator, image: example.com/operator:v1}
    - {name: proxy, image: example.com/proxy:v1}
---
kind: Example
spec:
  containers:
    - {name: patched}
`
	rc, err := IndexRenderedContainers([]byte(render))
	if err != nil {
		t.Fatalf("IndexRenderedContainers() error = %v", err)
	}
	tests := []struct {
		name      string
		container string
		want      []string
	}{
		{"no such name", "missing", nil},
		{"init container, image as written", "setup", []string{"example.com/setup"}},
		{"one image in two documents", "proxy", []string{"example.com/proxy:v1"}},
		{"two images in two documents", "operator", []string{"example.com/operator:v1", "example.com/operator:v2"}},
		{"no image", "patched", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rc.Images(tt.container); !slices.Equal(got, tt.want) {
				t.Errorf("Images(%q) = %q, want %q", tt.container, got, tt.want)
			}
		})
	}
}
