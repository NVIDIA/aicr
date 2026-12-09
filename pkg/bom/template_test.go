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
            - *initEnv
        - name: sidecar
          image: example.com/sidecar
          env:
            - name: REPO
              value: example.com/side
            - name: TAG
              value: 1.10
---
apiVersion: batch/v1
kind: CronJob
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: job
              image: example.com/job:v1
              command: ["run", "--reloader", "example.com/reloader:v1"]
            - name: templated
              image: example.com/templated:{{ .Values.tag }}
              args: ["--templated={{ .Values.flag }}"]
              env:
                - name: TEMPLATED
                  value: "{{ .Values.image }}"
                - name: NO_VALUE
            - name: gated
              {{- if .Values.mirror }}
              image: mirror.example.com/gated:v1
              {{- else }}
              image: example.com/gated:v1
              {{- end }}
              env:
                {{- with .Values.extra }}
                - name: EXTRA_IMAGE
                  value: example.com/extra:v1
                {{- end }}
                - name: BRANCH_IMAGE
                  {{- if .Values.mirror }}
                  value: mirror.example.com/branch:v1
                  {{- else }}
                  value: example.com/branch:v1
                  {{- end }}
                {{- if .Values.mirror }}
                - name: ENTRY_IMAGE
                  value: mirror.example.com/entry:v1
                {{- else }}
                - name: ENTRY_IMAGE
                  value: example.com/entry:v1
                {{- end }}
                - name: UNGATED_IMAGE
                  value: example.com/ungated:v1
              args:
                {{- range .Values.flags }}
                - --ranged=example.com/ranged:v1
                {{- end }}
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
		{"env", `{{env "AGENT_IMAGE"}}`, "example.com/agent:v7", ""},
		{"env equal on every container", `example.com/x:{{env "TAG"}}`, "example.com/x:1.10", ""},
		{"env differing across containers", `{{env "REPO"}}/x:1`, "", "2 values"},
		{"containerEnv", `{{containerEnv "operator" "REPO"}}/x:{{containerEnv "operator" "TAG"}}`, "example.com/ops/x:1.10", ""},
		{"containerEnv of another container", `{{containerEnv "sidecar" "REPO"}}/x:1`, "example.com/side/x:1", ""},
		{"containerEnv from an aliased entry", `{{containerEnv "operator" "INIT_IMAGE"}}`, "example.com/initc:v2", ""},
		{"env unset", `{{env "MISSING"}}`, "", "sets no env MISSING"},
		{"env from valueFrom", `{{env "FROM_SECRET"}}`, "", "does not show"},
		{"env from a Helm action", `{{env "TEMPLATED"}}`, "", "does not show"},
		{"env with no value", `{{env "NO_VALUE"}}`, "", "does not show"},
		{"arg from a Helm action", `{{arg "--templated"}}`, "", "Helm action"},
		{"imageTag from a Helm action", `example.com/x:{{imageTag "templated"}}`, "", "Helm action"},
		{"env inside a with block", `{{env "EXTRA_IMAGE"}}`, "", "does not show"},
		{"env value repeated in both branches of an if", `{{env "BRANCH_IMAGE"}}`, "", "does not show"},
		{"env entry repeated in both branches of an if", `{{env "ENTRY_IMAGE"}}`, "", "does not show"},
		{"env after a closed block", `{{env "UNGATED_IMAGE"}}`, "example.com/ungated:v1", ""},
		{"arg inside a range block", `{{arg "--ranged"}}`, "", "Helm action"},
		{"imageTag set in both branches of an if", `example.com/x:{{imageTag "gated"}}`, "", "Helm action"},
		{"arg with equals, matching command", `{{arg "--reloader"}}`, "example.com/reloader:v1", ""},
		{"arg as next element", `{{arg "--base"}}`, "example.com/base:v3", ""},
		{"arg unset", `{{arg "--nope"}}`, "", "sets no flag --nope"},
		{"imageTag", `example.com/initc:{{imageTag "operator"}}`, "example.com/initc:v2.1.0", ""},
		{"imageTag of an init container", `example.com/x:{{imageTag "init"}}`, "example.com/x:1.0", ""},
		{"imageTag of an untagged image", `example.com/x:{{imageTag "sidecar"}}`, "", "has no tag"},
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

func TestIndexRenderedContainers(t *testing.T) {
	tests := []struct {
		name    string
		docs    []string
		wantErr bool
	}{
		{"no documents", nil, false},
		{"empty document", []string{""}, false},
		{"documents across inputs", []string{templateRender, "kind: ConfigMap\ndata: {a: b}\n"}, false},
		{"unrendered helm actions", []string{"{{- if .Values.on }}\nkind: ConfigMap\n{{- end }}\n"}, false},
		{"malformed yaml", []string{"a: [b"}, true},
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
