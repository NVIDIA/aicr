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

package bom

import (
	stderrors "errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"gopkg.in/yaml.v3"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestEachYAMLDocument(t *testing.T) {
	// A plain sentinel, so stderrors.Is matches only stop itself, not another
	// error with the same text or code.
	stop := stderrors.New("stop")
	tests := []struct {
		name     string
		in       string
		stopAt   string // value of a at which fn returns stop, empty for never
		want     []string
		wantStop bool
		wantCode errors.ErrorCode // empty when no decode error is expected
	}{
		{name: "every document once", in: "a: 1\n---\na: 2\n---\na: 3\n", want: []string{"1", "2", "3"}},
		{name: "empty input", in: ""},
		{name: "fn error stops iteration", in: "a: 1\n---\na: 2\n---\na: 3\n", stopAt: "2",
			want: []string{"1", "2"}, wantStop: true},
		{name: "malformed document", in: "a: 1\n---\na: [b\n", want: []string{"1"},
			wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			err := EachYAMLDocument([]byte(tt.in), func(doc *yaml.Node) error {
				v := mappingScalar(doc.Content[0], "a")
				got = append(got, v)
				if v == tt.stopAt {
					return stop
				}
				return nil
			})
			switch {
			case tt.wantStop:
				// stop's dynamic type rules out any wrapper that still holds
				// stop, such as stderrors.Join or a StructuredError.
				if !stderrors.Is(err, stop) || reflect.TypeOf(err) != reflect.TypeOf(stop) {
					t.Errorf("EachYAMLDocument() error = %v, want fn's error unchanged", err)
				}
			case tt.wantCode != "":
				errorstest.WantReportedCode(t, err, tt.wantCode)
			case err != nil:
				t.Fatalf("EachYAMLDocument() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("EachYAMLDocument() visited %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExtractImagesFromYAML(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		inFile string
		want   []string
	}{
		{
			name: "single deployment",
			in: `apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      containers:
        - name: app
          image: nvcr.io/nvidia/gpu-operator:v25.3.0
`,
			want: []string{"nvcr.io/nvidia/gpu-operator:v25.3.0"},
		},
		{
			name: "init and main containers",
			in: `apiVersion: apps/v1
kind: DaemonSet
spec:
  template:
    spec:
      initContainers:
        - image: busybox:1.36
      containers:
        - image: ghcr.io/foo/bar:v1
        - image: ghcr.io/foo/bar:v1
`,
			want: []string{"busybox:1.36", "ghcr.io/foo/bar:v1"},
		},
		{
			name: "multi-document yaml",
			in: `apiVersion: v1
kind: Pod
spec:
  containers:
    - image: docker.io/nginx:1.27
---
apiVersion: v1
kind: Pod
spec:
  containers:
    - image: quay.io/jetstack/cert-manager-controller:v1.20.2
`,
			want: []string{
				"docker.io/nginx:1.27",
				"quay.io/jetstack/cert-manager-controller:v1.20.2",
			},
		},
		{
			name: "skips unrendered templates and empty",
			in: `apiVersion: v1
kind: Pod
spec:
  containers:
    - image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"
    - image: ""
    - image: registry.k8s.io/pause:3.10
`,
			want: []string{"registry.k8s.io/pause:3.10"},
		},
		{
			name: "yaml mixed with helm template directives",
			in: `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: ib-node-config
  labels:
    app: ib-node-config
    app.kubernetes.io/managed-by: {{ .Release.Service }}
    helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
spec:
  template:
    spec:
      containers:
        - name: node
          image: busybox:1.36
        - name: dyn
          image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"
`,
			want: []string{"busybox:1.36"},
		},
		{
			name: "helm template control flow blocks",
			in: `apiVersion: v1
kind: Pod
spec:
  {{- if .Values.scheduling.enabled }}
  nodeSelector:
    {{- toYaml .Values.scheduling.nodeSelector | nindent 4 }}
  {{- end }}
  containers:
    {{- range .Values.images }}
    - image: pytorch/pytorch:2.9.1-cuda12.8-cudnn9-runtime
    {{- end }}
`,
			want: []string{"pytorch/pytorch:2.9.1-cuda12.8-cudnn9-runtime"},
		},
		{
			name: "image referenced via yaml anchor and alias",
			in: `defaults: &defaults
  image: ghcr.io/example/sidecar:v1
spec:
  containers:
    - name: app
      image: nvcr.io/nvidia/gpu-operator:v25.3.0
    - <<: *defaults
      name: sidecar
`,
			want: []string{
				"ghcr.io/example/sidecar:v1",
				"nvcr.io/nvidia/gpu-operator:v25.3.0",
			},
		},
		{
			name: "image value is a direct scalar alias",
			in: `commonImage: &img ghcr.io/example/shared:v2
spec:
  containers:
    - name: app
      image: *img
    - name: other
      image: nvcr.io/nvidia/gpu-operator:v25.3.0
`,
			want: []string{
				"ghcr.io/example/shared:v2",
				"nvcr.io/nvidia/gpu-operator:v25.3.0",
			},
		},
		{
			name: "CRD-style triplet with repository, image, and version siblings",
			in: `apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: doca3.2.0-25.10
  rdmaSharedDevicePlugin:
    repository: nvcr.io/nvidia/mellanox
    image: k8s-rdma-shared-dev-plugin
    version: network-operator-v26.1.0
`,
			want: []string{
				"nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10",
				"nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin:network-operator-v26.1.0",
			},
		},
		{
			// network-operator renders a `version: sha256:<hex>` as
			// <repository>/<image>@sha256:<hex>, the OFED driver from 25.10.
			name: "CRD triplet with a digest version joins it with @",
			in: `apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: sha256:9a831bfdf85f313b1f5749b7c9b2673bb8fff18b4ff768c9242dabaa4468e449
  rdmaSharedDevicePlugin:
    image: k8s-rdma-shared-dev-plugin
    repository: nvcr.io/nvidia/mellanox
    version: sha256:2d28133fdee8c263e19b4d0656bf58d30513c9d13e47ef84bd68c5499b3c18ce
`,
			want: []string{
				"nvcr.io/nvidia/mellanox/doca-driver@sha256:9a831bfdf85f313b1f5749b7c9b2673bb8fff18b4ff768c9242dabaa4468e449",
				"nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:2d28133fdee8c263e19b4d0656bf58d30513c9d13e47ef84bd68c5499b3c18ce",
			},
		},
		{
			name: "CRD-style pair with image and version siblings (no repository)",
			in: `spec:
  packages:
    nvidia-setup-kernel:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-setup
      version: "0.2.2"
    nvidia-tuned:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuned
      version: "0.3.0"
`,
			want: []string{
				"ghcr.io/nvidia/nodewright-packages/nvidia-setup:0.2.2",
				"ghcr.io/nvidia/nodewright-packages/nvidia-tuned:0.3.0",
			},
		},
		{
			// Skyhook Package CRD carries the OCI digest in a sibling
			// `containerSHA` scalar rather than splicing it into `image`.
			// The extractor folds it onto the combined ref as `@<sha>`
			// so digest-pin checks see the pinned reference.
			name: "Skyhook Package with containerSHA sibling folds in as digest",
			in: `spec:
  packages:
    nvidia-tuning-gke:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuning-gke
      version: "0.1.2"
      containerSHA: sha256:6671d49f006afdbeefd8858f1fa1216f7748205bc42edab3340210a2cc459a81
`,
			want: []string{
				"ghcr.io/nvidia/nodewright-packages/nvidia-tuning-gke:0.1.2@sha256:6671d49f006afdbeefd8858f1fa1216f7748205bc42edab3340210a2cc459a81",
			},
		},
		{
			name: "Skyhook Package with a sha512 containerSHA",
			in: `spec:
  packages:
    nvidia-tuning-gke:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuning-gke
      version: "0.1.2"
      containerSHA: sha512:` + strings.Repeat("ab", 64) + `
`,
			want: []string{"ghcr.io/nvidia/nodewright-packages/nvidia-tuning-gke:0.1.2@sha512:" + strings.Repeat("ab", 64)},
		},
		{
			// An inline `@digest` in `image` wins over a sibling
			// `containerSHA`; the extractor must not double-append or
			// silently overwrite. This protects the case where someone
			// pins via the image field directly and also leaves a stale
			// containerSHA.
			name: "inline @digest in image takes precedence over containerSHA sibling",
			in: `spec:
  packages:
    pkg:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuned@sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7
      containerSHA: sha256:0000000000000000000000000000000000000000000000000000000000000000
`,
			want: []string{
				"ghcr.io/nvidia/nodewright-packages/nvidia-tuned@sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7",
			},
		},
		{
			// A Helm value fills the digest in at render time, so it is not a
			// malformed digest: an in-line pin still wins, and without one the
			// tagged reference is all the survey can record.
			name: "unresolved Helm containerSHA is not validated",
			in: `spec:
  packages:
    pinned:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuned@sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7
      containerSHA: "{{ .Values.tunedDigest }}"
    templated:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-setup
      version: "0.10.0"
      containerSHA: {{ .Values.setupDigest }}
`,
			want: []string{
				"ghcr.io/nvidia/nodewright-packages/nvidia-setup:0.10.0",
				"ghcr.io/nvidia/nodewright-packages/nvidia-tuned@sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7",
			},
		},
		{
			// Regression: previously the function bailed out of the
			// repository prepend whenever `image` contained any slash,
			// which silently dropped the registry when `image` was a
			// multi-segment path under `repository`.
			name: "CRD triplet prepends repository even when image has slashes",
			in: `apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io
    image: nvidia/mellanox/doca-driver
    version: doca3.2.0-25.10
`,
			want: []string{
				"nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10",
			},
		},
		{
			name: "CRD triplet does not override an already-qualified image",
			in: `spec:
  containers:
    - image: docker.io/library/busybox:1.36
      repository: someother/registry
      version: 9.9.9
`,
			want: []string{"docker.io/library/busybox:1.36"},
		},
		{
			name: "image inside deeply nested CR with CRD triplet at top level",
			in: `apiVersion: nvidia.com/v1
kind: ClusterPolicy
spec:
  driver:
    image: driver
    repository: nvcr.io/nvidia
    version: 580.105.08
  toolkit:
    spec:
      template:
        spec:
          containers:
            - image: nvcr.io/nvidia/k8s/container-toolkit:v1.18.0
`,
			want: []string{
				"nvcr.io/nvidia/driver:580.105.08",
				"nvcr.io/nvidia/k8s/container-toolkit:v1.18.0",
			},
		},
		{
			name: "operator image mappings with name repository and tag",
			in: `apiVersion: kai.scheduler/v1
kind: Config
metadata:
  name: kai-config
spec:
  binder:
    service:
      image:
        name: binder
        repository: ghcr.io/kai-scheduler/kai-scheduler
        tag: &kaiTag v0.14.1
        pullPolicy: IfNotPresent
  scheduler:
    service:
      image:
        name: scheduler
        repository: ghcr.io/kai-scheduler/kai-scheduler/
        tag: *kaiTag
  operator:
    image:
      repository: ghcr.io/kai-scheduler/kai-scheduler/operator
      tag: v0.14.1
`,
			want: []string{
				"ghcr.io/kai-scheduler/kai-scheduler/binder:v0.14.1",
				"ghcr.io/kai-scheduler/kai-scheduler/operator:v0.14.1",
				"ghcr.io/kai-scheduler/kai-scheduler/scheduler:v0.14.1",
			},
		},
		{
			name: "operator image mapping skips unresolved templates and incomplete descriptors",
			in: `spec:
  templated:
    image:
      name: "{{ .Values.image.name }}"
      repository: ghcr.io/example
      tag: v1.0.0
  missing:
    image:
      tag: v1.0.0
`,
			want: []string{},
		},
		{
			// A trailing slash on repository must be trimmed in the
			// name-absent fallback too, not only when repository is
			// prepended to a separate name.
			name: "operator image mapping trims trailing repository slash in name fallback",
			in: `spec:
  operator:
    image:
      repository: ghcr.io/kai-scheduler/kai-scheduler/
      tag: v0.14.1
`,
			want: []string{"ghcr.io/kai-scheduler/kai-scheduler:v0.14.1"},
		},
		{
			// tag: "" and tag: null are the Helm "use appVersion" idiom —
			// treated like an absent tag, emitting an untagged reference
			// rather than failing the survey.
			name: "operator image mapping treats empty and null tag as absent",
			in: `spec:
  empty:
    image:
      repository: ghcr.io/example/empty-tag
      tag: ""
  nulltag:
    image:
      repository: ghcr.io/example/null-tag
      tag:
`,
			want: []string{
				"ghcr.io/example/empty-tag",
				"ghcr.io/example/null-tag",
			},
		},
		{
			// Bitnami-style and Helm-chart patterns split the image reference
			// into separate repository, tag, and digest sibling fields. The
			// digest is appended as @<digest> so the extracted reference is
			// fully pinned and digest-pin tests see the correct form.
			name: "operator image mapping with separate digest field produces tag@digest ref",
			in: `spec:
  db:
    image:
      repository: docker.io/library/postgres
      tag: "17.4"
      digest: sha256:304ab813518754228f9f792f79d6da36359b82d8ecf418096c636725f8c930ad
      pullPolicy: IfNotPresent
`,
			want: []string{
				"docker.io/library/postgres:17.4@sha256:304ab813518754228f9f792f79d6da36359b82d8ecf418096c636725f8c930ad",
			},
		},
		{
			name: "operator image mapping with a sha512 digest field",
			in: `spec:
  db:
    image:
      repository: docker.io/library/postgres
      tag: "17.4"
      digest: sha512:` + strings.Repeat("ab", 64) + `
`,
			want: []string{"docker.io/library/postgres:17.4@sha512:" + strings.Repeat("ab", 64)},
		},
		{
			// Charts that optionally carry a digest pin ship digest: "" or
			// digest: null as a "not pinned" default. Treat like an absent
			// digest rather than failing the whole survey.
			name: "operator image mapping treats empty and null digest as absent",
			in: `spec:
  empty:
    image:
      repository: ghcr.io/example/unpinned
      tag: v1
      digest: ""
  null:
    image:
      repository: ghcr.io/example/unpinned-null
      tag: v1
      digest:
`,
			want: []string{
				"ghcr.io/example/unpinned-null:v1",
				"ghcr.io/example/unpinned:v1",
			},
		},
		{
			// The name-present branch combined with a sibling digest field
			// must produce a fully-pinned reference.
			name: "operator image mapping with name repository tag and digest produces pinned ref",
			in: `spec:
  binder:
    image:
      name: binder
      repository: ghcr.io/kai
      tag: v1
      digest: sha256:6c3c624b58dbbcd3c0dd82b4c53f04194d1247c6eebdaab7c610cf7d66709b3b
`,
			want: []string{
				"ghcr.io/kai/binder:v1@sha256:6c3c624b58dbbcd3c0dd82b4c53f04194d1247c6eebdaab7c610cf7d66709b3b",
			},
		},
		{
			// When the repository already carries an inline @digest, the
			// sibling digest field must not re-append a different digest.
			// The inline digest is preserved and the sibling is ignored.
			name: "operator image mapping does not double-append digest when ref already has one",
			in: `spec:
  pinned:
    image:
      repository: ghcr.io/example/pinned@sha256:6c3c624b58dbbcd3c0dd82b4c53f04194d1247c6eebdaab7c610cf7d66709b3b
      tag: v1
      digest: sha256:304ab813518754228f9f792f79d6da36359b82d8ecf418096c636725f8c930ad
`,
			want: []string{
				"ghcr.io/example/pinned@sha256:6c3c624b58dbbcd3c0dd82b4c53f04194d1247c6eebdaab7c610cf7d66709b3b",
			},
		},
		{
			// Some charts apply an operator CR through a post-install hook
			// Job instead of templating it as a first-class resource. The
			// CR is serialized as a literal block scalar inside a
			// ConfigMap `data` value that the Job mounts and applies. The
			// walker must recurse into that embedded document, not just
			// the outer ConfigMap, to find each operand's `image:` mapping.
			name:   "image mappings embedded in a ConfigMap data scalar",
			inFile: "embedded-operator-cr-configmap.yaml",
			want: []string{
				"ghcr.io/example/operator/binder:v1.0.0",
				"ghcr.io/example/operator/nodescaleadjuster:v1.0.0",
				"ghcr.io/example/operator/scheduler:v1.0.0",
			},
		},
		{
			// A multi-line scalar that is not itself well-formed YAML (an
			// embedded shell script, here) must not be treated as an
			// embedded document. The walker silently gives up on it
			// rather than erroring the whole survey.
			name:   "multi-line non-YAML scalar in a ConfigMap is not treated as embedded YAML",
			inFile: "entrypoint-script-configmap.yaml",
			want:   []string{},
		},
		{
			// A multi-line scalar that does happen to parse as YAML but
			// decodes to a plain scalar (folded prose with no mapping or
			// sequence structure) must not be recursed into either. Only
			// content that decodes to real structure is an embedded doc.
			name:   "multi-line prose scalar that parses as a plain YAML scalar is not recursed into",
			inFile: "readme-configmap.yaml",
			want:   []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			if tt.inFile != "" {
				data, err := os.ReadFile(filepath.Join("testdata", tt.inFile))
				if err != nil {
					t.Fatalf("read testdata: %v", err)
				}
				in = string(data)
			}
			got, err := ExtractImagesFromYAML([]byte(in))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExtractImagesFromYAML_ContainerValues(t *testing.T) {
	const (
		operator = "nvcr.io/nvidia/example-operator:v1.0.0"
		reloader = "quay.io/prometheus-operator/prometheus-config-reloader:v0.90.1"
		digest   = "sha256:9b5a29b1a2ab4dd15e6bb1b9e0ad6d8ad2d4e1c2c8d1a5d3e3b8f6e2a1c0d9f8"
	)
	sha384Digest := "sha384:" + strings.Repeat("ab", 48)
	sha512Digest := "sha512:" + strings.Repeat("ab", 64)
	tests := []struct {
		name string
		// container holds the members of a container mapping other than its
		// image. The image is operator, which is always extracted.
		container string
		// doc is the whole input, for a case the generated Pod cannot express.
		doc  string
		want []string
	}{
		{
			name: "env value",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{reloader},
		},
		{
			name:      "flag=value arg",
			container: "args:\n  - --prometheus-config-reloader=" + reloader,
			want:      []string{reloader},
		},
		{
			name:      "flag value split at the first equals sign",
			container: "args:\n  - --env=IMAGE=quay.io/team/worker:v1",
		},
		{
			name: "repeated env name replaced by a later literal",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/stale:v1
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{reloader},
		},
		{
			name: "env value followed by a literal of another name",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: OTHER
    value: plain`,
			want: []string{reloader},
		},
		{
			name: "repeated env name after a reference to another name",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/stale:v1
  - name: OTHER
    value: $(SOME_OTHER)
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{reloader},
		},
		{
			name: "repeated env name referenced by a later entry",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/first:v1
  - name: RELOADER_ARG
    value: $(RELOADER_IMAGE)
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{"quay.io/team/first:v1", reloader},
		},
		{
			name: "repeated env name behind an escaped reference",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/stale:v1
  - name: RELOADER_ARG
    value: $$(RELOADER_IMAGE)
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{reloader},
		},
		{
			name: "repeated env name referenced after an escaped dollar",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/first:v1
  - name: RELOADER_ARG
    value: $$$(RELOADER_IMAGE)
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{"quay.io/team/first:v1", reloader},
		},
		{
			name: "repeated env name expanded into itself",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: RELOADER_IMAGE
    value: $(RELOADER_IMAGE)`,
			want: []string{reloader},
		},
		{
			name: "repeated env name before an optional valueFrom",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: RELOADER_IMAGE
    valueFrom:
      configMapKeyRef:
        name: images
        key: reloader
        optional: true`,
			want: []string{reloader},
		},
		{
			name: "repeated env name before a null valueFrom",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: RELOADER_IMAGE
    valueFrom: null`,
			want: nil,
		},
		{
			name: "repeated env name before a value with an empty valueFrom",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/stale:v1
  - name: RELOADER_IMAGE
    value: ` + reloader + `
    valueFrom:`,
			want: []string{reloader},
		},
		{
			name: "repeated env name before a valueFrom mapping tagged null",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: RELOADER_IMAGE
    valueFrom: !!null {configMapKeyRef: {name: images, key: reloader, optional: true}}`,
			want: []string{reloader},
		},
		{
			name:      "single-dash flag=value arg",
			container: "args:\n  - -reloader-image=" + reloader,
			want:      []string{reloader},
		},
		{
			name:      "flag then value args",
			container: "args:\n  - --prometheus-config-reloader\n  - " + reloader,
			want:      []string{reloader},
		},
		{
			name:      "command element",
			container: "command:\n  - /manager\n  - --agent-image=ghcr.io/nvidia/nodewright/agent:v0.15.0",
			want:      []string{"ghcr.io/nvidia/nodewright/agent:v0.15.0"},
		},
		{
			name:      "digest",
			container: "args:\n  - --agent-image=ghcr.io/nvidia/nodewright/agent@" + digest,
			want:      []string{"ghcr.io/nvidia/nodewright/agent@" + digest},
		},
		{
			name:      "tag and digest",
			container: "args:\n  - --agent-image=ghcr.io/nvidia/nodewright/agent:v0.15.0@" + digest,
			want:      []string{"ghcr.io/nvidia/nodewright/agent:v0.15.0@" + digest},
		},
		{
			name:      "sha512 digest",
			container: "args:\n  - --agent-image=ghcr.io/nvidia/nodewright/agent@" + sha512Digest,
			want:      []string{"ghcr.io/nvidia/nodewright/agent@" + sha512Digest},
		},
		{
			name:      "sha384 digest",
			container: "args:\n  - --agent-image=ghcr.io/nvidia/nodewright/agent@" + sha384Digest,
			want:      []string{"ghcr.io/nvidia/nodewright/agent@" + sha384Digest},
		},
		{
			name:      "registry with port",
			container: "args:\n  - --image=registry.example.com:5000/team/app:v2\n  - --mirror=localhost:5000/app:v2",
			want:      []string{"localhost:5000/app:v2", "registry.example.com:5000/team/app:v2"},
		},
		{
			name:      "localhost without a port",
			container: "args:\n  - --mirror=localhost/app:v2",
			want:      []string{"localhost/app:v2"},
		},
		{
			name: "env alias",
			container: `env:
  - &reloaderEnv
    name: RELOADER_IMAGE
    value: ` + reloader + `
  - *reloaderEnv`,
			want: []string{reloader},
		},
		{
			name: "beside a non-scalar arg",
			container: `args:
  - {mode: fast}
  - --prometheus-config-reloader=` + reloader,
			want: []string{reloader},
		},
		{
			name: "command and env decode after a non-scalar arg",
			container: `args:
  - {mode: fast}
command:
  - --agent-image=ghcr.io/nvidia/nodewright/agent:v0.15.0
env:
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{"ghcr.io/nvidia/nodewright/agent:v0.15.0", reloader},
		},
		{
			name: "host and port",
			container: `args:
  - --otlp-endpoint=svc:4317
  - --collector=otel-collector.monitoring.svc:4317
env:
  - name: OTEL_ENDPOINT
    value: svc:4317`,
		},
		{
			name:      "url",
			container: "args:\n  - --registry-url=https://quay.io/prometheus-operator/prometheus-config-reloader:v0.90.1",
		},
		{
			name:      "file path",
			container: "args:\n  - --config=/etc/quay.io/config:v1\n  - --dir=./nvcr.io/cache:v1",
		},
		{
			name:      "untagged repository",
			container: "args:\n  - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader",
		},
		{
			name: "registry on its own",
			container: `args:
  - --registry=nvcr.io
  - --registry-with-port=nvcr.io:443
env:
  - name: REGISTRY
    value: nvcr.io/`,
		},
		{
			name:      "repository name without a registry host",
			container: "args:\n  - --image=prometheus-config-reloader:v0.90.1\n  - --cuda=nvidia/cuda:12.8.0\n  - --mirror=registry:5000/team/app:v1",
		},
		{
			name: "taint",
			container: `args:
  - --taint=nvidia.com/gpu:NoSchedule
  - --soft-taint=nvidia.com/gpu:PreferNoSchedule
  - --evict-taint=nvidia.com/gpu:NoExecute
  - --remove-taint=nvidia.com/gpu:NoSchedule-`,
		},
		{
			name:      "helm template placeholder",
			container: "args:\n  - --image=nvcr.io/nvidia/example:{{ .Values.tag }}",
		},
		{
			name:      "value inside a shell command",
			container: "command:\n  - sh\n  - -c\n  - exec /manager --image=" + reloader,
		},
		{
			name:      "bare flag",
			container: "args:\n  - --prometheus-config-reloader",
		},
		{
			name:      "uppercase repository",
			container: "args:\n  - --image=quay.io/Prometheus/reloader:v1",
		},
		{
			name: "env value shaped like a flag",
			container: `env:
  - name: RELOADER_ARGS
    value: --image=` + reloader,
		},
		{
			name: "env valueFrom",
			container: `env:
  - name: RELOADER_IMAGE
    valueFrom:
      configMapKeyRef:
        name: images
        key: ` + reloader,
		},
		{
			name: "malformed digest",
			container: `args:
  - --agent-image=ghcr.io/nvidia/nodewright/agent@sha256:abc
  - --agent-image=ghcr.io/nvidia/nodewright/agent@sha256:` + strings.ToUpper(digest[len("sha256:"):]),
		},
		{
			name: "structured image mapping",
			doc: `kind: Pod
spec:
  containers:
    - name: operator
      image:
        repository: nvcr.io/nvidia/example-operator
        tag: v1.0.0
      args:
        - --prometheus-config-reloader=` + reloader + `
`,
			want: []string{"nvcr.io/nvidia/example-operator:v1.0.0"},
		},
		{
			name: "aliased args key",
			doc: `names: &argsKey args
spec:
  containers:
    - image: quay.io/team/operator:v1
      *argsKey :
        - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/worker:v1"},
		},
		{
			name: "explicit args override merged args",
			doc: `defaults: &base
  args:
    - --worker-image=quay.io/team/default:v1
spec:
  containers:
    - <<: *base
      image: quay.io/team/operator:v1
      args:
        - --worker-image=quay.io/team/override:v1
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/override:v1"},
		},
		{
			name: "image and args through a sequence merge key",
			doc: `operator: &operator
  image: quay.io/team/operator:v1
worker: &worker
  args:
    - --worker-image=quay.io/team/worker:v1
spec:
  containers:
    - <<: [*operator, *worker]
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/worker:v1"},
		},
		{
			name: "merge target merged more than once",
			doc: `a0: &a0
  image: quay.io/team/operator:v1
a1: &a1
  <<: [*a0, *a0]
a2: &a2
  <<: [*a1, *a1]
spec:
  containers:
    - <<: *a2
      args:
        - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/worker:v1"},
		},
		{
			name: "quoted merge key is a string key",
			doc: `spec:
  containers:
    - image: quay.io/team/operator:v1
      "<<":
        args:
          - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "alias of a merge key is a string key",
			doc: `anchors: {&m <<: {}}
spec:
  containers:
    - image: quay.io/team/operator:v1
      *m : {image: null}
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "binary env value decodes",
			doc: `spec:
  containers:
    - image: quay.io/team/operator:v1
      env:
        - {name: HELPER, value: !!binary ZXhhbXBsZS5jb20vYTox}
`,
			want: []string{"example.com/a:1", "quay.io/team/operator:v1"},
		},
		{
			name: "binary env name decodes",
			doc: `spec:
  containers:
    - image: quay.io/team/operator:v1
      env:
        - {name: A, value: example.com/a:1}
        - {name: !!binary QQ==, value: x}
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "merge tag on other text is a string key",
			doc: `spec:
  containers:
    - image: quay.io/team/operator:v1
      !!merge foo: {image: null}
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "alias of a merge key passes no args",
			doc: `anchors: {&m <<: {}}
spec:
  containers:
    - image: quay.io/team/operator:v1
      *m :
        args:
          - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "earlier merge target wins",
			doc: `first: &first
  args:
    - --worker-image=quay.io/team/first:v1
second: &second
  args:
    - --worker-image=quay.io/team/second:v1
spec:
  containers:
    - <<: [*first, *second]
      image: quay.io/team/operator:v1
`,
			want: []string{"quay.io/team/first:v1", "quay.io/team/operator:v1"},
		},
		{
			name: "merge key after explicit args overrides them, as Kubernetes reads it",
			doc: `defaults: &base
  args:
    - --worker-image=quay.io/team/default:v1
spec:
  containers:
    - image: quay.io/team/operator:v1
      args:
        - --worker-image=quay.io/team/override:v1
      <<: *base
`,
			want: []string{"quay.io/team/default:v1", "quay.io/team/operator:v1"},
		},
		{
			name: "explicit args after the merge key win",
			doc: `defaults: &base
  args:
    - --worker-image=quay.io/team/default:v1
spec:
  containers:
    - image: quay.io/team/operator:v1
      <<: *base
      args:
        - --worker-image=quay.io/team/override:v1
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/override:v1"},
		},
		{
			name: "explicit empty image overrides a merged image",
			doc: `defaults: &base
  image: quay.io/team/operator:v1
spec:
  containers:
    - <<: *base
      image: ""
      args:
        - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1"},
		},
		{
			name: "image through a merge key",
			doc: `defaults: &base
  image: quay.io/team/operator:v1
spec:
  containers:
    - <<: *base
      args:
        - --worker-image=quay.io/team/worker:v1
`,
			want: []string{"quay.io/team/operator:v1", "quay.io/team/worker:v1"},
		},
		{
			name: "not a container",
			doc: `kind: Job
spec:
  args:
    - --prometheus-config-reloader=` + reloader + `
  env:
    - name: RELOADER_IMAGE
      value: ` + reloader + `
`,
			want: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, want := tt.doc, tt.want
			if in == "" {
				var b strings.Builder
				b.WriteString("kind: Pod\nspec:\n  containers:\n    - name: operator\n      image: " + operator + "\n")
				for line := range strings.SplitSeq(tt.container, "\n") {
					b.WriteString("      " + line + "\n")
				}
				in = b.String()
				want = append([]string{operator}, want...)
				sort.Strings(want)
			}
			got, err := ExtractImagesFromYAML([]byte(in))
			if err != nil {
				t.Fatalf("ExtractImagesFromYAML() error = %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("ExtractImagesFromYAML() = %v, want %v", got, want)
			}
		})
	}
}

func TestEnvReferencesMatchesKubeletExpansion(t *testing.T) {
	for _, v := range []string{
		"", "$", "$$", "$(A)", "$$(A)", "$$$(A)", "$(A", "$(", "$()", "$(A))", "$($(A))", "$(A$(B)",
		"x$(A)y$(B)z", "$(A)$(", "$(A)$(B", "$x$(A)", "é$(A)", "$é$(A)", "$$$$(A)$$", "a$", "$(A)$$(B)",
	} {
		var want, got []string
		expansion.Expand(v, func(name string) string {
			want = append(want, name)
			return ""
		})
		envReferences(v, func(name string) { got = append(got, name) })
		if !slices.Equal(got, want) {
			t.Errorf("envReferences(%q) = %q, want %q as kubelet's expansion reads them", v, got, want)
		}
	}
}

func TestEnvReferencesStopsAtAnUnclosedReference(t *testing.T) {
	// A scan that looks for ")" again after each of these 2^21 unclosed
	// references reads about 4*10^12 bytes.
	v := strings.Repeat("$(", 1<<21)
	done := make(chan struct{})
	go func() {
		defer close(done)
		envReferences(v, func(string) {})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("envReferences() did not return in 5s, so it scans past an unclosed reference")
	}
}

func TestExtractImageSitesFromYAML_UnclosedEnvReferences(t *testing.T) {
	doc := "image: example.com/op:1\nenv:\n" +
		"  - {name: HELPER, value: example.com/helper:1}\n" +
		"  - {name: NOTE, value: \"" + strings.Repeat("$(", 1<<19) + "\"}\n"
	sites, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{
		"document:image":       "example.com/op:1",
		"document:env[HELPER]": "example.com/helper:1",
	}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestContainerValueImagesScansEachMappingOnce(t *testing.T) {
	var doc yaml.Node
	in := "image: quay.io/team/operator:v1\nargs:\n  - --worker-image=quay.io/team/worker:v1\n"
	if err := yaml.Unmarshal([]byte(in), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	x := &extraction{
		containers: map[*yaml.Node]*containerFields{},
		scanned:    map[*yaml.Node][]passedImage{},
		elements:   map[*yaml.Node]*passedElement{},
	}
	want := []passedImage{{image: "quay.io/team/worker:v1", field: "args", name: "--worker-image", index: 0}}
	if got, err := containerValueImages(n, x); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("first containerValueImages() = %v, %v, want %v", got, err, want)
	}
	if found, ok := x.scanned[n]; !ok || found != nil {
		t.Errorf("scanned[n] = %v, %v, want a nil marker when x keeps no sites", found, ok)
	}
	if got, err := containerValueImages(n, x); err != nil || got != nil {
		t.Errorf("second containerValueImages() = %v, %v, want nil", got, err)
	}
}

func TestPassedElementsDecodeASharedEnvNodeOnce(t *testing.T) {
	var doc yaml.Node
	in := "- {name: &n !!binary SEVMUEVS, value: &v !!binary ZXhhbXBsZS5jb20vYTox}\n" +
		strings.Repeat("- {name: *n, value: *v}\n", 3)
	if err := yaml.Unmarshal([]byte(in), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	x := &extraction{
		elements: map[*yaml.Node]*passedElement{},
		values:   map[*yaml.Node]*passedElement{},
		nameIDs:  map[*yaml.Node]nameID{},
	}
	got, err := x.passedElements(doc.Content[0], yaml.MappingNode)
	if err != nil || len(got) != 4 {
		t.Fatalf("passedElements() = %d elements, %v, want 4", len(got), err)
	}
	for i, e := range got {
		if e.nameText != "HELPER" || e.value != "example.com/a:1" {
			t.Fatalf("element %d = %q=%q, want HELPER=example.com/a:1", i, e.nameText, e.value)
		}
		if unsafe.StringData(e.nameText) != unsafe.StringData(got[0].nameText) ||
			unsafe.StringData(e.value) != unsafe.StringData(got[0].value) {

			t.Errorf("element %d holds its own decoded text, want the text decoded once for its shared nodes", i)
		}
		if e.refs != got[0].refs {
			t.Errorf("element %d has its own references, want those of its shared value node", i)
		}
	}
}

func TestDecodedScalarReadsNoMappingKeys(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("{"+strings.Repeat("a: 1, ", 200)+"}"), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	var got string
	// Decoding the mapping would report each of its 19,900 duplicate key pairs.
	if allocs := testing.AllocsPerRun(10, func() { got = decodedScalar(n) }); got != "" || allocs > 10 {
		t.Errorf("decodedScalar() = %q with %.0f allocations, want \"\" without reading the keys", got, allocs)
	}
}

func TestContainerValueImagesFindsEnvReferencesOnlyBesideAnEnvImage(t *testing.T) {
	for _, tt := range []struct {
		name, env string
		found     bool
	}{
		{"no env image", "[{name: A, value: $(B)}, {name: C, value: x}]", false},
		{"no env image, shared value", "[{name: A, value: &v $(B)}, {name: C, value: *v}]", false},
		{"an env image", "[{name: A, value: $(B)}, {name: C, value: example.com/c:1}]", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte("image: quay.io/team/operator:v1\nenv: "+tt.env+"\n"), &doc); err != nil {
				t.Fatalf("yaml.Unmarshal() error = %v", err)
			}
			n := doc.Content[0]
			x := &extraction{
				containers: map[*yaml.Node]*containerFields{},
				scanned:    map[*yaml.Node][]passedImage{},
				elements:   map[*yaml.Node]*passedElement{},
				values:     map[*yaml.Node]*passedElement{},
				nameIDs:    map[*yaml.Node]nameID{},
			}
			if _, err := containerValueImages(n, x); err != nil {
				t.Fatalf("containerValueImages() error = %v", err)
			}
			e := x.elements[mappingValue(n, "env").Content[0]]
			if e == nil || e.refs.found != tt.found {
				t.Fatalf("references of $(B) found = %v, want %v", e != nil && e.refs.found, tt.found)
			}
			if tt.found && !slices.Equal(e.refs.names, []nameID{internName("B")}) {
				t.Errorf("references = %v, want B", e.refs.names)
			}
		})
	}
}

func TestCountGroupReturnsTheStoredToken(t *testing.T) {
	x := &extraction{
		budget: &siteBudget{limit: 1 << 20},
		lists:  map[string][]string{},
		groups: map[string]*claimGroup{},
	}
	base := strings.Repeat("k", 1<<10)
	first := x.countGroup("sites", base, nil)
	used := x.budget.used
	for i := range 3 {
		if got := x.countGroup("sites", base, nil); got != first || unsafe.StringData(got) != unsafe.StringData(first) {
			t.Fatalf("claim %d returned its own token, want the group's stored token", i+2)
		}
	}
	if x.budget.used != used || x.groups[first].count != 4 {
		t.Errorf("used = %d, count = %d, want %d and 4, the token charged once", x.budget.used, x.groups[first].count, used)
	}
}

func TestContainerFieldsOfEndsMergeCycle(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("&self\n<<: *self\nimage: quay.io/team/operator:v1\n"), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	got := containerFieldsOf(n, map[*yaml.Node]*containerFields{}, nil)
	if want := (containerFields{image: n.Content[3]}); got != want {
		t.Errorf("containerFieldsOf() = %+v, want %+v", got, want)
	}
}

func TestContainerFieldsOfChargesMergeTargets(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("a: &a {image: example.com/a:1}\nc: {<<: [*a, *a, *a], args: []}\n"), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	c := mappingValue(doc.Content[0], "c")
	budget := &siteBudget{limit: 1 << 20, aliasLimit: 1 << 20}
	if got := containerFieldsOf(c, map[*yaml.Node]*containerFields{}, budget); got.image == nil || budget.aliasVisits != 3 {
		t.Errorf("containerFieldsOf() image = %v, alias visits = %d, want the merged image and 3 visits", got.image, budget.aliasVisits)
	}
	spent := &siteBudget{limit: 1 << 20}
	if got := containerFieldsOf(c, map[*yaml.Node]*containerFields{}, spent); got.image != nil || spent.aliasVisits != 1 {
		t.Errorf("containerFieldsOf() image = %v, alias visits = %d, want no merge read past the limit", got.image, spent.aliasVisits)
	}
}

func TestExtractImageSitesFromYAML_ContainerMergePastBudgetStops(t *testing.T) {
	// The merge target counts once when the mapping is walked and once when
	// its container fields are read, and nothing is walked after that.
	doc := []byte("x: {<<: {}}\n")
	if _, _, _, err := extractImages(doc, &siteBudget{limit: 1 << 20, aliasLimit: 2}, false); err != nil {
		t.Fatalf("extractImages() error = %v, want none at the limit", err)
	}
	_, sites, _, err := extractImages(doc, &siteBudget{limit: 1 << 20, aliasLimit: 1}, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
}

func TestContainerFieldsOfUsesMemo(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("image: quay.io/team/operator:v1\n"), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	cached := &yaml.Node{Kind: yaml.ScalarNode, Value: "quay.io/team/cached:v1"}
	tests := []struct {
		name  string
		entry *containerFields
		want  containerFields
	}{
		{"resolved entry is reused", &containerFields{image: cached}, containerFields{image: cached}},
		{"entry still being resolved ends a cycle", nil, containerFields{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			memo := map[*yaml.Node]*containerFields{n: tt.entry}
			if got := containerFieldsOf(n, memo, nil); got != tt.want {
				t.Errorf("containerFieldsOf() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestExtractImagesFromYAML_InvalidStructuredImageDescriptor(t *testing.T) {
	tests := []struct {
		name       string
		descriptor string
		wantField  string
	}{
		{
			name: "null name",
			descriptor: `name: null
      repository: ghcr.io/kai-scheduler/kai-scheduler
      tag: v0.14.1`,
			wantField: "name",
		},
		{
			name: "null repository",
			descriptor: `name: binder
      repository: ~
      tag: v0.14.1`,
			wantField: imageRepositoryKey,
		},
		{
			name: "non-scalar tag",
			descriptor: `name: binder
      repository: ghcr.io/kai-scheduler/kai-scheduler
      tag:
        - v0.14.1`,
			wantField: "tag",
		},
		{
			name: "registry member present",
			descriptor: `registry: nvcr.io
      repository: nvidia/foo
      tag: v1`,
			wantField: "registry",
		},
		{
			name: "empty name",
			descriptor: `name: ""
      repository: ghcr.io/kai-scheduler/kai-scheduler
      tag: v0.14.1`,
			wantField: "name",
		},
		{
			name: "non-scalar name",
			descriptor: `name:
        - binder
      repository: ghcr.io/kai-scheduler/kai-scheduler
      tag: v0.14.1`,
			wantField: "name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := "spec:\n  binder:\n    image:\n      " + tt.descriptor + "\n"
			_, err := ExtractImagesFromYAML([]byte(input))
			if err == nil {
				t.Fatal("expected invalid structured image descriptor error")
			}
			if !IsInvalidStructuredImageDescriptor(err) {
				t.Errorf("IsInvalidStructuredImageDescriptor(%v) = false, want true", err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("field %q", tt.wantField)) {
				t.Errorf("error %q does not identify field %q", err.Error(), tt.wantField)
			}
		})
	}
}

// TestExtractImagesFromYAML_DescriptorErrorLineMatchesFile pins that a
// descriptor error reports the line number of the original file, not of the
// buffer with directive-only Helm lines stripped: stripHelmTemplates must
// blank those lines out rather than delete them.
func TestExtractImagesFromYAML_DescriptorErrorLineMatchesFile(t *testing.T) {
	input := `{{- if .Values.enabled }}
{{- $tag := .Values.tag }}
spec:
  binder:
    image:
      name: ""
      repository: ghcr.io/kai-scheduler/kai-scheduler
`
	// `name: ""` sits on line 6 of the file; with the two directive-only
	// lines deleted it would misreport as line 4.
	_, err := ExtractImagesFromYAML([]byte(input))
	if err == nil {
		t.Fatal("expected invalid structured image descriptor error")
	}
	if !strings.Contains(err.Error(), "line 6") {
		t.Errorf("error %q does not report original file line 6", err.Error())
	}
}

func TestExtractImagesFromYAML_MalformedInput(t *testing.T) {
	_, err := ExtractImagesFromYAML([]byte(`apiVersion: v1
kind: Pod
spec:
  containers:
    - image: [unclosed
`))
	if err == nil {
		t.Fatal("expected decode error for malformed YAML")
	}
}

// TestExtractImagesFromYAML_InvalidCRDDigest exercises the fail-loud
// guard for digests held in CRD sibling fields. A `containerSHA`, or a
// `version` that starts with `sha256:`, that digestform.IsAccepted refuses
// must surface as an invalidStructuredImageDescriptorError. Mirror discovery,
// the BOM survey and embedded-YAML scalars fail closed only on that error
// class. Any other error is downgraded to a warning and the manifest's images
// are dropped.
func TestExtractImagesFromYAML_InvalidCRDDigest(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantSub string
	}{
		{
			name: "sha256 prefix but short hex",
			in: `spec:
  packages:
    pkg:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuned
      version: "0.3.0"
      containerSHA: sha256:abc123
`,
			wantSub: `field "containerSHA" at line 6, column 21 must be a digest such as sha256:<64 lowercase hex chars>, got "sha256:abc123"`,
		},
		{
			name: "digest version with short hex",
			in: `spec:
  rdmaSharedDevicePlugin:
    image: k8s-rdma-shared-dev-plugin
    repository: nvcr.io/nvidia/mellanox
    version: sha256:abc123
`,
			wantSub: `field "version" at line 5, column 14 must be a digest such as sha256:<64 lowercase hex chars>, got "sha256:abc123"`,
		},
		{
			name: "digest version alongside containerSHA",
			in: `spec:
  packages:
    pkg:
      image: ghcr.io/nvidia/nodewright-packages/nvidia-tuned
      version: sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7
      containerSHA: sha256:cc99c8c0675f3752f5081f0978ae57174368952ca0bb5fcac07640fe62c156c7
`,
			wantSub: `field "version" at line 5, column 16 is a digest while containerSHA is also set`,
		},
		{
			// An inline @digest in image still wins over a well-formed
			// sibling digest, but a malformed one is rejected, not skipped.
			name: "malformed digest version beside an inline-pinned image",
			in: `spec:
  rdmaSharedDevicePlugin:
    repository: nvcr.io/nvidia/mellanox
    image: k8s-rdma-shared-dev-plugin@sha256:2d28133fdee8c263e19b4d0656bf58d30513c9d13e47ef84bd68c5499b3c18ce
    version: sha256:abc123
`,
			wantSub: `field "version" at line 5, column 14`,
		},
		{
			// walkEmbeddedYAMLScalar propagates only descriptor errors, so a
			// plain error here would vanish without even a warning.
			name: "malformed digest version inside an embedded YAML scalar",
			in: `apiVersion: v1
kind: ConfigMap
data:
  policy.yaml: |
    spec:
      rdmaSharedDevicePlugin:
        image: k8s-rdma-shared-dev-plugin
        repository: nvcr.io/nvidia/mellanox
        version: sha256:abc123
`,
			wantSub: `field "version" at line 5, column 14`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ExtractImagesFromYAML([]byte(tt.in))
			if err == nil {
				t.Fatal("expected error for malformed CRD digest")
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantSub)
			}
			if !IsInvalidStructuredImageDescriptor(err) {
				t.Errorf("error %v is not an invalid structured image descriptor; callers would downgrade it to a warning", err)
			}
		})
	}
}

// TestExtractImagesFromYAML_InvalidDigestInMapping exercises the fail-loud
// guard for the structured image descriptor's `digest` field. Any value that
// digestform.IsAccepted refuses must surface as an
// invalidStructuredImageDescriptorError so mirror-discovery and BOM-generation
// callers that gate on IsInvalidStructuredImageDescriptor fail closed rather
// than warning-and-continuing with the image omitted.
func TestExtractImagesFromYAML_InvalidDigestInMapping(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantSub string
	}{
		{
			name: "sha256 prefix but truncated hex in digest field",
			in: `spec:
  db:
    image:
      repository: docker.io/library/postgres
      tag: "17.4"
      digest: sha256:abc123
`,
			wantSub: `field "digest"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ExtractImagesFromYAML([]byte(tt.in))
			if err == nil {
				t.Fatal("expected error for malformed digest field")
			}
			if !IsInvalidStructuredImageDescriptor(err) {
				t.Errorf("IsInvalidStructuredImageDescriptor(%v) = false, want true", err)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantSub)
			}
		})
	}
}

func TestParseImageRef(t *testing.T) {
	tests := []struct {
		in       string
		registry string
		repo     string
		tag      string
		digest   string
	}{
		{"nvcr.io/nvidia/gpu-operator:v25.3.0", "nvcr.io", "nvidia/gpu-operator", "v25.3.0", ""},
		{"docker.io/library/busybox:1.36", "docker.io", "library/busybox", "1.36", ""},
		// Single-segment Docker Hub refs canonicalize to library/<name>
		// so they de-dupe with their fully-qualified docker.io/library/...
		// counterparts.
		{"busybox:1.36", "docker.io", "library/busybox", "1.36", ""},
		{"nginx", "docker.io", "library/nginx", "", ""},
		{"localhost:5000/myimg:dev", "localhost:5000", "myimg", "dev", ""},
		{
			in:       "gke.gcr.io/pause:3.8@sha256:880e63f94b145e46f1b1082bb71b85e21f16b99b180b9996407d61240ceb9830",
			registry: "gke.gcr.io",
			repo:     "pause",
			tag:      "3.8",
			digest:   "sha256:880e63f94b145e46f1b1082bb71b85e21f16b99b180b9996407d61240ceb9830",
		},
		{
			in:       "602401143452.dkr.ecr.us-west-2.amazonaws.com/eks/aws-efa-k8s-device-plugin:v0.5.18",
			registry: "602401143452.dkr.ecr.us-west-2.amazonaws.com",
			repo:     "eks/aws-efa-k8s-device-plugin",
			tag:      "v0.5.18",
		},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := ParseImageRef(tt.in)
			if got.Registry != tt.registry {
				t.Errorf("registry: got %q, want %q", got.Registry, tt.registry)
			}
			if got.Repository != tt.repo {
				t.Errorf("repository: got %q, want %q", got.Repository, tt.repo)
			}
			if got.Tag != tt.tag {
				t.Errorf("tag: got %q, want %q", got.Tag, tt.tag)
			}
			if got.Digest != tt.digest {
				t.Errorf("digest: got %q, want %q", got.Digest, tt.digest)
			}
		})
	}
}

func TestPURL(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{
			// Tag-only (current common case): tag stands in for digest in
			// the version slot; repository_url includes the full artifact path.
			in:   "nvcr.io/nvidia/gpu-operator:v25.3.0",
			want: "pkg:oci/gpu-operator@v25.3.0?repository_url=nvcr.io/nvidia/gpu-operator",
		},
		{
			in:   "docker.io/library/busybox:1.36",
			want: "pkg:oci/busybox@1.36?repository_url=docker.io/library/busybox",
		},
		{
			// Single-segment Docker Hub ref canonicalizes to library/<name>
			// so it produces the same PURL as docker.io/library/busybox:1.36.
			in:   "busybox:1.36",
			want: "pkg:oci/busybox@1.36?repository_url=docker.io/library/busybox",
		},
		{
			in:   "ghcr.io/foo/bar:v1",
			want: "pkg:oci/bar@v1?repository_url=ghcr.io/foo/bar",
		},
		{
			in:   "nginx",
			want: "pkg:oci/nginx?repository_url=docker.io/library/nginx",
		},
		{
			// Digest + tag: digest is the canonical version, tag goes in
			// qualifiers per the purl-spec.
			in:   "gke.gcr.io/pause:3.8@sha256:abc123",
			want: "pkg:oci/pause@sha256:abc123?repository_url=gke.gcr.io/pause&tag=3.8",
		},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := ParseImageRef(tt.in).PURL()
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsLikelyImage(t *testing.T) {
	cases := map[string]bool{
		// Real refs: registry-host first segment, or a tag, or a digest.
		"nvcr.io/nvidia/gpu-operator:v1": true,
		"nvcr.io/nvidia/driver":          true, // registry host, no tag yet
		"busybox:1.36":                   true, // tag-only, single segment
		"localhost:5000/myimg":           true, // localhost registry
		"foo@sha256:abc":                 true, // digest only
		// Rejected: empty, sentinel, templated, paths.
		"":                    false,
		"null":                false,
		"true":                false,
		"{{ .Values.image }}": false,
		"/etc/foo":            false,
		"./local":             false,
		// Rejected: bare scalars with no tag, digest, or registry host.
		// These appear when the BOM extractor lifts a chart-default
		// placeholder from a disabled CRD-style block (e.g.,
		// vgpuManager.image=vgpu-manager with vgpuManager.enabled=false).
		// `nvidia/cuda` covers the two-segment case: even a
		// `<namespace>/<name>` shape is rejected when there's no tag,
		// digest, or registry host — Docker Hub's `library/` fallback
		// is applied later by ParseImageRef and only to true
		// single-segment refs.
		"plain-name":   false,
		"nvidia/cuda":  false,
		"vgpu-manager": false,
		"driver":       false,
	}
	for in, want := range cases {
		if got := isLikelyImage(in); got != want {
			t.Errorf("isLikelyImage(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestExtractImageSetFromYAML_Drivers(t *testing.T) {
	const digest = "sha256:9a831bfdf85f313b1f5749b7c9b2673bb8fff18b4ff768c9242dabaa4468e449"
	tests := []struct {
		name        string
		in          string
		wantImages  []string
		wantDrivers []DriverImage
	}{
		{
			name: "ClusterPolicy spec.driver",
			in: `kind: ClusterPolicy
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: 580.105.08
  toolkit:
    repository: nvcr.io/nvidia/k8s
    image: container-toolkit
    version: v1.18.0
`,
			wantImages:  []string{"nvcr.io/nvidia/k8s/container-toolkit:v1.18.0"},
			wantDrivers: []DriverImage{{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:580.105.08"}},
		},
		{
			name: "ClusterPolicy driver switched off and precompiled",
			in: `kind: ClusterPolicy
spec:
  driver:
    enabled: false
    usePrecompiled: true
    repository: nvcr.io/nvidia
    image: driver
    version: "580"
`,
			wantDrivers: []DriverImage{{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:580", Precompiled: true, Disabled: true}},
		},
		{
			name: "NVIDIADriver spec",
			in: `kind: NVIDIADriver
spec:
  repository: nvcr.io/nvidia
  image: driver
  version: 595.91.07
  usePrecompiled: false
`,
			wantDrivers: []DriverImage{{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:595.91.07"}},
		},
		{
			name: "NicClusterPolicy ofedDriver",
			in: `kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: doca3.2.0-25.10-1.2.8.0-2
    forcePrecompiled: true
  rdmaSharedDevicePlugin:
    repository: nvcr.io/nvidia/mellanox
    image: k8s-rdma-shared-dev-plugin
    version: network-operator-v26.1.0
`,
			wantImages: []string{"nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin:network-operator-v26.1.0"},
			wantDrivers: []DriverImage{{
				Kind: DriverKindDOCA, Site: "ofedDriver", Ref: "nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10-1.2.8.0-2", Precompiled: true,
			}},
		},
		{
			name: "digest version keeps the digest reference",
			in: `kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: ` + digest + `
`,
			wantDrivers: []DriverImage{{Kind: DriverKindDOCA, Site: "ofedDriver", Ref: "nvcr.io/nvidia/mellanox/doca-driver@" + digest}},
		},
		{
			name: "ClusterPolicy gdrcopy and gds are drivers that honor their own enabled",
			in: `kind: ClusterPolicy
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: 580.105.08
  gdrcopy:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: gdrdrv
    version: v2.6
  gds:
    enabled: false
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: 2.29.4
`,
			wantDrivers: []DriverImage{
				{Kind: DriverKindGPU, Site: "gdrcopy", Ref: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.6"},
				{Kind: DriverKindGPU, Site: "gds", Ref: "nvcr.io/nvidia/cloud-native/nvidia-fs:2.29.4", Disabled: true},
				{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:580.105.08"},
			},
		},
		{
			name: "ClusterPolicy driver off disables the gdrcopy and gds sidecars",
			in: `kind: ClusterPolicy
spec:
  driver:
    enabled: false
    repository: nvcr.io/nvidia
    image: driver
    version: 580.105.08
  gdrcopy:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: gdrdrv
    version: v2.6
  gds:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: 2.29.4
  vgpuManager:
    enabled: true
    repository: nvcr.io/nvidia
    image: vgpu-manager
    version: "550.1"
`,
			wantDrivers: []DriverImage{
				{Kind: DriverKindGPU, Site: "gdrcopy", Ref: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.6", Disabled: true},
				{Kind: DriverKindGPU, Site: "gds", Ref: "nvcr.io/nvidia/cloud-native/nvidia-fs:2.29.4", Disabled: true},
				{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:580.105.08", Disabled: true},
				{Kind: DriverKindGPU, Site: "vgpuManager", Ref: "nvcr.io/nvidia/vgpu-manager:550.1"},
			},
		},
		{
			name: "NVIDIADriver spec.gdrcopy is a driver",
			in: `kind: NVIDIADriver
spec:
  repository: nvcr.io/nvidia
  image: driver
  version: 595.91.07
  gdrcopy:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: gdrdrv
    version: v2.6
`,
			wantDrivers: []DriverImage{
				{Kind: DriverKindGPU, Site: "gdrcopy", Ref: "nvcr.io/nvidia/cloud-native/gdrdrv:v2.6"},
				{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:595.91.07"},
			},
		},
		{
			name: "gdrcopy under another kind is a plain image",
			in: `kind: ConfigMap
spec:
  gdrcopy:
    repository: nvcr.io/nvidia/cloud-native
    image: gdrdrv
    version: v2.6
`,
			wantImages: []string{"nvcr.io/nvidia/cloud-native/gdrdrv:v2.6"},
		},
		{
			name: "ofedDriver under another kind is a plain image",
			in: `kind: ConfigMap
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: doca3.2.0
`,
			wantImages: []string{"nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0"},
		},
		{
			name: "driver key under another kind is a plain image",
			in: `kind: Deployment
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: 580.105.08
`,
			wantImages: []string{"nvcr.io/nvidia/driver:580.105.08"},
		},
		{
			name: "NicClusterPolicy embedded in a ConfigMap",
			in: `kind: ConfigMap
data:
  policy.yaml: |
    kind: NicClusterPolicy
    spec:
      ofedDriver:
        repository: nvcr.io/nvidia/mellanox
        image: doca-driver
        version: doca3.2.0
`,
			wantDrivers: []DriverImage{{Kind: DriverKindDOCA, Site: "ofedDriver", Ref: "nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0"}},
		},
		{
			name: "multi-document input resolves kind per document",
			in: `kind: ClusterPolicy
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: 580.105.08
---
kind: Deployment
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: 1.0.0
`,
			wantImages:  []string{"nvcr.io/nvidia/driver:1.0.0"},
			wantDrivers: []DriverImage{{Kind: DriverKindGPU, Site: "driver", Ref: "nvcr.io/nvidia/driver:580.105.08"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set, err := ExtractImageSetFromYAML([]byte(tt.in))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if !reflect.DeepEqual(set.Images, append([]string{}, tt.wantImages...)) {
				t.Errorf("Images = %v, want %v", set.Images, tt.wantImages)
			}
			if !reflect.DeepEqual(set.Drivers, tt.wantDrivers) {
				t.Errorf("Drivers = %+v, want %+v", set.Drivers, tt.wantDrivers)
			}

			// The legacy entry point keeps returning the raw policy references.
			legacy, err := ExtractImagesFromYAML([]byte(tt.in))
			if err != nil {
				t.Fatalf("ExtractImagesFromYAML() error = %v", err)
			}
			want := append([]string{}, tt.wantImages...)
			for _, d := range tt.wantDrivers {
				want = append(want, d.Ref)
			}
			sort.Strings(want)
			if !reflect.DeepEqual(legacy, want) {
				t.Errorf("ExtractImagesFromYAML() = %v, want %v", legacy, want)
			}
		})
	}
}

func TestExtractImageSetFromYAML_InvalidDescriptor(t *testing.T) {
	_, err := ExtractImageSetFromYAML([]byte(`kind: NicClusterPolicy
spec:
  ofedDriver:
    repository: nvcr.io/nvidia/mellanox
    image: doca-driver
    version: sha256:not-a-digest
`))
	if !IsInvalidStructuredImageDescriptor(err) {
		t.Errorf("ExtractImageSetFromYAML() error = %v, want invalid structured image descriptor", err)
	}
}

func TestExtractImageSitesFromYAML(t *testing.T) {
	const doc = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: ns
spec:
  template:
    spec:
      initContainers:
        - name: init
          image: example.com/init:1
      containers:
        - name: app
          image: example.com/app:1
          env:
            - name: HELPER_IMAGE
              value: example.com/helper:1
        - image: example.com/noname:1
---
kind: Custom
metadata:
  name: c
spec:
  image:
    repository: example.com/struct
    tag: "2"
---
kind: NicClusterPolicy
metadata:
  name: nic
spec:
  rdmaSharedDevicePlugin:
    image: k8s-rdma-shared-dev-plugin
    repository: ghcr.io/mellanox
    version: v1.5.1
---
kind: ConfigMap
metadata:
  name: cm
data:
  values.yaml: |
    image: example.com/embedded:3
    other: x
---
kind: Job
metadata:
  name: j
spec:
  template:
    spec:
      containers:
        - name: c
          image: example.com/job:1
---
kind: Job
metadata:
  name: j
spec:
  template:
    spec:
      containers:
        - name: c
          image: example.com/job:2
---
image: example.com/bare-doc:1
---
kind: ClusterPolicy
metadata:
  name: cp
spec:
  driver:
    repository: nvcr.io/nvidia
    image: driver
    version: "580.65.06"
`
	want := map[string]string{
		"apps/v1 Deployment ns/web:spec.template.spec.initContainers[init].image":        "example.com/init:1",
		"apps/v1 Deployment ns/web:spec.template.spec.containers[app].image":             "example.com/app:1",
		"apps/v1 Deployment ns/web:spec.template.spec.containers[app].env[HELPER_IMAGE]": "example.com/helper:1",
		"apps/v1 Deployment ns/web:spec.template.spec.containers[1].image":               "example.com/noname:1",
		`"" Custom c:spec.image`:                                    "example.com/struct:2",
		`"" NicClusterPolicy nic:spec.rdmaSharedDevicePlugin.image`: "ghcr.io/mellanox/k8s-rdma-shared-dev-plugin:v1.5.1",
		`"" ConfigMap cm:data["values.yaml"]|document:image`:        "example.com/embedded:3",
		`"" Job j:spec.template.spec.containers[c].image`:           "example.com/job:1",
		`"" Job j#2:spec.template.spec.containers[c].image`:         "example.com/job:2",
		"document:image": "example.com/bare-doc:1",
	}
	got, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExtractImageSitesFromYAML() = %v, want %v", got, want)
	}

	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	images := slices.Compact(slices.Sorted(maps.Values(got)))
	if !slices.Equal(images, set.Images) {
		t.Errorf("site images = %v, want the set's images %v", images, set.Images)
	}
}

func TestExtractImageSitesFromYAML_SameTemplateSameSites(t *testing.T) {
	render := func(appImage string) []byte {
		return []byte(`kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: app
          image: ` + appImage + `
        - name: side
          image: example.com/side:1
`)
	}
	before, err := ExtractImageSitesFromYAML(render("example.com/app:1"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	after, err := ExtractImageSitesFromYAML(render("example.com/app@sha256:" + strings.Repeat("a", 64)))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))) {
		t.Errorf("sites = %v and %v, want the same sites", before, after)
	}
}

func TestKeySetClaim(t *testing.T) {
	s := newKeySet()
	bases := []string{"a", "a#3", "a", "a", "a", "b"}
	got := make([]string, 0, len(bases))
	for _, base := range bases {
		got = append(got, s.claim(base))
	}
	want := []string{"a", "a#3", "a#2", "a#4", "a#5", "b"}
	if !slices.Equal(got, want) {
		t.Errorf("claims = %v, want %v", got, want)
	}
	if s.next["a"] != 6 {
		t.Errorf("next count of a = %d, want 6, so a later claim does not search from 2", s.next["a"])
	}
	// A count below the resume point is not searched again, even once free.
	delete(s.taken, "a#2")
	if got := s.claim("a"); got != "a#6" {
		t.Errorf("claim after freeing a#2 = %q, want a#6", got)
	}
}

// aliasBomb returns a document whose aliases nest depth levels deep, each
// level using the one below ten times, so leaf, a flow mapping, expands to
// 10^depth copies.
func aliasBomb(depth int, leaf string) string {
	var b strings.Builder
	b.WriteString("l0: &l0 " + leaf + "\n")
	for i := 1; i <= depth; i++ {
		fmt.Fprintf(&b, "l%d: &l%d [%s]\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*l%d, ", i-1), 10), ", "))
	}
	return b.String()
}

func TestExtractImageSitesFromYAML_SiteBudget(t *testing.T) {
	images := aliasBomb(4, "{image: example.com/a:1}")
	embedded := "kind: ConfigMap\ndata:\n  doc: |\n" +
		"    " + strings.ReplaceAll(strings.TrimSuffix(images, "\n"), "\n", "\n    ") + "\n"
	tests := []struct {
		name       string
		doc        string
		limit      int64
		aliasLimit int64
		wantErr    string
	}{
		{"within budget", aliasBomb(2, "{image: example.com/a:1}"), 1 << 20, 1 << 20, ""},
		{"aliases past the byte budget", images, 1 << 16, 1 << 20, "image sites exceed"},
		{"aliases past the byte budget in an embedded document", embedded, 1 << 16, 1 << 20, "image sites exceed"},
		{"aliases without images past the visit budget", aliasBomb(6, "{a: b}"), 1 << 20, 1000, "visits more than 1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			budget := &siteBudget{limit: tt.limit, aliasLimit: tt.aliasLimit}
			_, sites, _, err := extractImages([]byte(tt.doc), budget, false)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("extractImages() error = %v", err)
				}
				if len(sites) != 111 {
					t.Errorf("got %d sites, want 111", len(sites))
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			if budget.aliasVisits > tt.aliasLimit+1 {
				t.Errorf("visited %d nodes through aliases, want the walk to stop at %d", budget.aliasVisits, tt.aliasLimit+1)
			}
		})
	}
	set, err := ExtractImageSetFromYAML([]byte(embedded))
	if err != nil || !slices.Equal(set.Images, []string{"example.com/a:1"}) {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want example.com/a:1 and no error", set.Images, err)
	}
}

func TestExtractImageSitesFromYAML_SiteBudgetDuringEmbeddedMerge(t *testing.T) {
	var b strings.Builder
	// An explicit key, since an implicit one is limited to 1024 characters.
	b.WriteString("kind: ConfigMap\ndata:\n  ? " + strings.Repeat("k", 4096) + "\n  : |\n")
	for i := range 50 {
		fmt.Fprintf(&b, "    e%d: {image: example.com/a:1}\n", i)
	}
	budget := newSiteBudget()
	budget.limit = 20000
	_, sites, _, err := extractImages([]byte(b.String()), budget, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "image sites exceed")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
	if budget.used > budget.limit+5000 {
		t.Errorf("kept %d bytes, want the merge to stop within one site of the %d byte limit", budget.used, budget.limit)
	}
}

func TestExtractImageSitesWithListsFromYAML(t *testing.T) {
	tests := []struct {
		name      string
		doc       string
		wantSites map[string]string
		wantLists map[string][]string
	}{
		{
			name: "elements without names",
			doc:  "containers:\n  - image: example.com/a:1\n  - image: example.com/b:1\n",
			wantSites: map[string]string{
				"document:containers[0].image": "example.com/a:1",
				"document:containers[1].image": "example.com/b:1",
			},
			wantLists: map[string][]string{
				"document:containers[0].image": {"document:containers"},
				"document:containers[1].image": {"document:containers"},
			},
		},
		{
			name:      "mapping key written like an index",
			doc:       "\"images[0]\":\n  image: example.com/a:1\n",
			wantSites: map[string]string{`document:["images[0]"].image`: "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name:      "nested lists outermost first",
			doc:       "outer:\n  - inner:\n      - image: example.com/a:1\n",
			wantSites: map[string]string{"document:outer[0].inner[0].image": "example.com/a:1"},
			wantLists: map[string][]string{
				"document:outer[0].inner[0].image": {"document:outer", "document:outer[0].inner"},
			},
		},
		{
			name: "args by index and by flag",
			doc: `containers:
  - name: manager
    image: example.com/manager:1
    args: ["--verbose", "example.com/h:1", "--g-image=example.com/g:1"]
`,
			wantSites: map[string]string{
				"document:containers[manager].image":           "example.com/manager:1",
				"document:containers[manager].args[1]":         "example.com/h:1",
				"document:containers[manager].args[--g-image]": "example.com/g:1",
			},
			wantLists: map[string][]string{
				"document:containers[manager].args[1]": {"document:containers[manager].args"},
			},
		},
		{
			name: "documents that share an identity",
			doc:  "kind: Job\nmetadata: {name: j}\nimage: example.com/a:1\n---\nkind: Job\nmetadata: {name: j}\nimage: example.com/b:1\n",
			wantSites: map[string]string{
				`"" Job j:image`:   "example.com/a:1",
				`"" Job j#2:image`: "example.com/b:1",
			},
			wantLists: map[string][]string{
				`"" Job j:image`:   {`documents "\"\" Job j"`},
				`"" Job j#2:image`: {`documents "\"\" Job j"`},
			},
		},
		{
			name: "list elements that share a name",
			doc:  "items:\n  - {name: w, image: example.com/a:1}\n  - {name: w, image: example.com/b:1}\n  - {name: v, image: example.com/c:1}\n",
			wantSites: map[string]string{
				"document:items[w].image":   "example.com/a:1",
				"document:items[w]#2.image": "example.com/b:1",
				"document:items[v].image":   "example.com/c:1",
			},
			wantLists: map[string][]string{
				"document:items[w].image":   {"document:items[w]"},
				"document:items[w]#2.image": {"document:items[w]"},
			},
		},
		{
			name: "images that share a site",
			doc:  "spec:\n  image:\n    repository: example.com/a\n    tag: \"1\"\n  image: example.com/b:2\n",
			wantSites: map[string]string{
				"document:spec.image":   "example.com/a:1",
				"document:spec.image#2": "example.com/b:2",
			},
			wantLists: map[string][]string{
				"document:spec.image":   {"document:spec.image"},
				"document:spec.image#2": {"document:spec.image"},
			},
		},
		{
			name: "images passed under one repeated flag or env name",
			doc: `containers:
  - name: m
    image: example.com/m:1
    args: ["--image=example.com/a:1", "--image=example.com/b:1", "--once=example.com/c:1"]
    env:
      - {name: HELPER, value: example.com/d:1}
      - {name: CAPTURE, value: $(HELPER)}
      - {name: HELPER, value: example.com/e:1}
`,
			wantSites: map[string]string{
				"document:containers[m].image":           "example.com/m:1",
				"document:containers[m].args[--image]":   "example.com/a:1",
				"document:containers[m].args[--image]#2": "example.com/b:1",
				"document:containers[m].args[--once]":    "example.com/c:1",
				"document:containers[m].env[HELPER]":     "example.com/d:1",
				"document:containers[m].env[HELPER]#2":   "example.com/e:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].args[--image]":   {"document:containers[m].args[--image]"},
				"document:containers[m].args[--image]#2": {"document:containers[m].args[--image]"},
				"document:containers[m].env[HELPER]":     {"document:containers[m].env[HELPER]"},
				"document:containers[m].env[HELPER]#2":   {"document:containers[m].env[HELPER]"},
			},
		},
		{
			name: "objects under items of a kind that is not a List",
			doc: `apiVersion: example.com/v1
kind: Bundle
items:
  - {apiVersion: v1, kind: Pod, metadata: {name: p}, image: example.com/a:1}
`,
			wantSites: map[string]string{`example.com/v1 Bundle:items[object="v1 Pod p"].image`: "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "List item with a kind but no metadata",
			doc: `apiVersion: v1
kind: List
items:
  - {kind: Thing, name: t, image: example.com/a:1}
`,
			wantSites: map[string]string{"v1 List:items[t].image": "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "image merged into a container is sited as its own",
			doc: `base: &base {image: example.com/a:1}
containers:
  - name: m
    <<: *base
  - name: n
    <<: [*base]
`,
			wantSites: map[string]string{
				"document:base.image":          "example.com/a:1",
				"document:containers[m].image": "example.com/a:1",
				"document:containers[n].image": "example.com/a:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "passed images a container inherits through a merge are sited once",
			doc: `base: &base
  image: example.com/m:1
  args: ["--helper=example.com/h:1"]
containers:
  - name: m
    <<: *base
`,
			wantSites: map[string]string{
				"document:base.image":                   "example.com/m:1",
				"document:base.args[--helper]":          "example.com/h:1",
				"document:containers[m].image":          "example.com/m:1",
				"document:containers[m].args[--helper]": "example.com/h:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name:      "merge key after an own image overrides it",
			doc:       "containers:\n  - name: m\n    image: example.com/a:1\n    <<: {image: example.com/b:1}\n",
			wantSites: map[string]string{"document:containers[m].image": "example.com/b:1"},
			wantLists: map[string][]string{},
		},
		{
			name:      "earlier merge target in a list wins",
			doc:       "containers:\n  - name: m\n    <<: [{image: example.com/a:1}, {image: example.com/b:1}]\n",
			wantSites: map[string]string{"document:containers[m].image": "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "List envelope test reads a merged metadata.name",
			doc: `apiVersion: v1
kind: PodList
metadata: {<<: {name: p}}
items:
  - {apiVersion: v1, kind: Pod, metadata: {name: a}, image: example.com/a:1}
`,
			wantSites: map[string]string{`v1 PodList p:items[object="v1 Pod a"].image`: "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name:      "merge inside a structured descriptor applies in place",
			doc:       "spec:\n  image: {repository: example.com/a, tag: v1, <<: {tag: v2}}\n",
			wantSites: map[string]string{"document:spec.image": "example.com/a:v2"},
			wantLists: map[string][]string{},
		},
		{
			name:      "merged null containerSHA is absent",
			doc:       "spec:\n  image: example.com/a:1\n  <<: {containerSHA: null}\n",
			wantSites: map[string]string{"document:spec.image": "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "only the List envelope's own items are promoted",
			doc: `apiVersion: v1
kind: PodList
items: &it
  - {apiVersion: v1, kind: Pod, metadata: {name: p}, image: example.com/a:1}
other: *it
`,
			wantSites: map[string]string{
				"v1 Pod p:image": "example.com/a:1",
				`v1 PodList:other[object="v1 Pod p"].image`: "example.com/a:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "merge inside an env entry applies in place",
			doc: `containers:
  - name: m
    image: example.com/m:1
    env: [{name: HELPER, value: example.com/a:1, <<: {value: example.com/b:1}}]
`,
			wantSites: map[string]string{
				"document:containers[m].image":       "example.com/m:1",
				"document:containers[m].env[HELPER]": "example.com/b:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "null env entry is skipped",
			doc: `containers:
  - name: m
    image: example.com/m:1
    env: [{value: example.com/helper:1}, null]
`,
			wantSites: map[string]string{
				"document:containers[m].image":  "example.com/m:1",
				"document:containers[m].env[0]": "example.com/helper:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].env[0]": {"document:containers[m].env"},
			},
		},
		{
			name: "alias key names the path by the key it resolves to",
			doc: `names: [&slot worker]
spec:
  *slot :
    image: example.com/a:1
  slot:
    image: example.com/b:1
`,
			wantSites: map[string]string{
				"document:spec.worker.image": "example.com/a:1",
				"document:spec.slot.image":   "example.com/b:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "env entry whose name does not decode keeps its value",
			doc: `containers:
  - name: m
    image: example.com/m:1
    env: [junk, {name: [HELPER], value: example.com/helper:1}]
`,
			wantSites: map[string]string{
				"document:containers[m].image":  "example.com/m:1",
				"document:containers[m].env[1]": "example.com/helper:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].env[1]": {"document:containers[m].env"},
			},
		},
		{
			name: "alias to an env entry whose name does not decode",
			doc: `defs: [&e {name: [HELPER], value: example.com/helper:1}]
containers:
  - name: m
    image: example.com/m:1
    env: [*e]
`,
			wantSites: map[string]string{
				"document:containers[m].image":  "example.com/m:1",
				"document:containers[m].env[0]": "example.com/helper:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].env[0]": {"document:containers[m].env"},
			},
		},
		{
			name: "descriptor under an alias key that resolves to image",
			doc: `keys: [&k image]
spec:
  *k : {repository: example.com/a, tag: "1"}
`,
			wantSites: map[string]string{"document:spec.image": "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "alias key that resolves to image overrides a merged image",
			doc: `keys: [&k image]
containers:
  - name: m
    <<: {image: example.com/a:1}
    *k : example.com/b:1
`,
			wantSites: map[string]string{"document:containers[m].image": "example.com/b:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "scalar where an env entry belongs is skipped",
			doc: `containers:
  - name: m
    image: example.com/m:1
    env: [{value: example.com/a:1}, junk]
`,
			wantSites: map[string]string{
				"document:containers[m].image":  "example.com/m:1",
				"document:containers[m].env[0]": "example.com/a:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].env[0]": {"document:containers[m].env"},
			},
		},
		{
			name: "objects under items of a named resource whose kind ends in List",
			doc: `apiVersion: example.com/v1
kind: ImagePolicyList
metadata: {name: p}
items:
  - {apiVersion: v1, kind: Pod, metadata: {name: a}, image: example.com/a:1}
`,
			wantSites: map[string]string{
				`example.com/v1 ImagePolicyList p:items[object="v1 Pod a"].image`: "example.com/a:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "objects under items of a typed list",
			doc: `apiVersion: v1
kind: PodList
metadata: {resourceVersion: "1"}
items:
  - {apiVersion: v1, kind: Pod, metadata: {name: a}, image: example.com/a:1}
`,
			wantSites: map[string]string{"v1 Pod a:image": "example.com/a:1"},
			wantLists: map[string][]string{},
		},
		{
			name: "records of a custom resource whose kind ends in List",
			doc: `apiVersion: example.com/v1
kind: ImageAllowList
items:
  - {name: a, image: example.com/a:1}
  - {name: b, image: example.com/b:1}
`,
			wantSites: map[string]string{
				"example.com/v1 ImageAllowList:items[a].image": "example.com/a:1",
				"example.com/v1 ImageAllowList:items[b].image": "example.com/b:1",
			},
			wantLists: map[string][]string{},
		},
		{
			name: "args and env elements after one that does not decode",
			doc: `containers:
  - name: m
    image: example.com/m:1
    args: [{mode: fast}, example.com/h:1]
    env: [junk, {value: example.com/e:1}]
`,
			wantSites: map[string]string{
				"document:containers[m].image":   "example.com/m:1",
				"document:containers[m].args[1]": "example.com/h:1",
				"document:containers[m].env[1]":  "example.com/e:1",
			},
			wantLists: map[string][]string{
				"document:containers[m].args[1]": {"document:containers[m].args"},
				"document:containers[m].env[1]":  {"document:containers[m].env"},
			},
		},
		{
			name: "embedded document under an element without a name",
			doc: `items:
  - data: |
      kind: Inner
      list:
        - image: example.com/e:1
`,
			wantSites: map[string]string{`document:items[0].data|"" Inner:list[0].image`: "example.com/e:1"},
			wantLists: map[string][]string{
				`document:items[0].data|"" Inner:list[0].image`: {"document:items", `document:items[0].data|"" Inner:list`},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sites, lists, err := ExtractImageSitesWithListsFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesWithListsFromYAML() error = %v", err)
			}
			if !maps.Equal(sites, tt.wantSites) {
				t.Errorf("sites = %v, want %v", sites, tt.wantSites)
			}
			if !maps.EqualFunc(lists, tt.wantLists, slices.Equal) {
				t.Errorf("lists = %v, want %v", lists, tt.wantLists)
			}
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if want := slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
				for _, img := range tt.wantSites {
					if !yield(img, true) {
						return
					}
				}
			}))); !slices.Equal(set.Images, want) {
				t.Errorf("ExtractImageSetFromYAML() images = %v, want %v", set.Images, want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_SiteBudgetDuringPassedImages(t *testing.T) {
	var b strings.Builder
	// An explicit key, since an implicit one is limited to 1024 characters.
	b.WriteString("? " + strings.Repeat("k", 4096) + "\n:\n  image: example.com/manager:1\n  args:\n")
	for i := range 200 {
		fmt.Fprintf(&b, "    - example.com/a:%d\n", i)
	}
	budget := newSiteBudget()
	budget.limit = 20000
	_, sites, _, err := extractImages([]byte(b.String()), budget, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "image sites exceed")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
	if budget.used > budget.limit+5000 {
		t.Errorf("kept %d bytes, want the walk to stop within one site of the %d byte limit", budget.used, budget.limit)
	}
}

func TestExtractImageSitesFromYAML_SiteBudgetDuringDescriptors(t *testing.T) {
	var b strings.Builder
	// An explicit key, since an implicit one is limited to 1024 characters.
	b.WriteString("? " + strings.Repeat("k", 4096) + "\n:\n")
	for i := range 200 {
		fmt.Fprintf(&b, "  image: {repository: example.com/a, tag: \"%d\"}\n", i)
	}
	budget := newSiteBudget()
	budget.limit = 20000
	_, sites, _, err := extractImages([]byte(b.String()), budget, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "image sites exceed")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
	if budget.used > budget.limit+5000 {
		t.Errorf("kept %d bytes, want the walk to stop within one site of the %d byte limit", budget.used, budget.limit)
	}
}

func TestExtractImageSitesFromYAML_MergedKeyOverriddenByOwnKey(t *testing.T) {
	digest := "example.com/a@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, doc, want string
	}{
		{"image only through a merge", "containers:\n  - name: m\n    <<: {image: example.com/a:1}\n", "example.com/a:1"},
		{"own image beside the merge", "containers:\n  - name: m\n    <<: {image: example.com/a:1}\n    image: " + digest + "\n", digest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if want := map[string]string{"document:containers[m].image": tt.want}; !maps.Equal(sites, want) {
				t.Errorf("sites = %v, want %v", sites, want)
			}
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil || !slices.Equal(set.Images, []string{tt.want}) {
				t.Errorf("ExtractImageSetFromYAML() = %v, %v, want only %s", set.Images, err, tt.want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_MergeExpansionCountsAsAliasVisits(t *testing.T) {
	inline := func(base string) string {
		var b strings.Builder
		b.WriteString("base: &base\n" + base + "items:\n")
		for range 100 {
			b.WriteString("  - {<<: *base}\n")
		}
		return b.String()
	}
	var keys, deep strings.Builder
	for i := range 20 {
		fmt.Fprintf(&keys, "  k%d: v\n", i)
	}
	deep.WriteString("  spec:\n")
	for i := range 50 {
		fmt.Fprintf(&deep, "    k%d: v\n", i)
	}
	for _, tt := range []struct {
		name       string
		doc        string
		aliasLimit int64
	}{
		{"each inherited key is charged", inline(keys.String()), 3000},
		{"an inherited value is walked as through an alias", inline(deep.String()), 1000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			budget := &siteBudget{limit: 1 << 20, aliasLimit: tt.aliasLimit}
			_, sites, _, err := extractImages([]byte(tt.doc), budget, false)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, fmt.Sprintf("visits more than %d", tt.aliasLimit))
			if sites != nil {
				t.Errorf("sites = %d entries, want nil with the error", len(sites))
			}
			if _, err := ExtractImageSetFromYAML([]byte(tt.doc)); err != nil {
				t.Errorf("ExtractImageSetFromYAML() error = %v, want none, as it keeps no budget", err)
			}
		})
	}
}

func TestExtractImageSetFromYAML_InheritedDriverFlags(t *testing.T) {
	doc := `apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata: {name: c}
spec:
  driver:
    <<: {enabled: false, usePrecompiled: true}
    repository: nvcr.io/nvidia
    image: driver
    version: "580.65.06"
`
	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	if len(set.Drivers) != 1 {
		t.Fatalf("drivers = %+v, want one", set.Drivers)
	}
	if d := set.Drivers[0]; !d.Disabled || !d.Precompiled {
		t.Errorf("driver = %+v, want Disabled and Precompiled from the merged flags", d)
	}
}

func TestExtractImageSetFromYAML_InheritedDriverOffDisablesSidecars(t *testing.T) {
	doc := `apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata: {name: c}
spec:
  driver:
    <<: {enabled: false}
    repository: nvcr.io/nvidia
    image: driver
    version: "580.65.06"
  gds:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: "2.26.6"
`
	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	if len(set.Drivers) != 2 {
		t.Fatalf("drivers = %+v, want the driver and gds", set.Drivers)
	}
	for _, d := range set.Drivers {
		if !d.Disabled {
			t.Errorf("driver %s = %+v, want Disabled, since spec.driver inherits enabled: false", d.Site, d)
		}
	}
}

func TestExtractImageSetFromYAML_DriverUnderAliasKey(t *testing.T) {
	doc := `apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata: {name: c}
keys: [&d driver]
spec:
  *d : {repository: nvcr.io/nvidia, image: driver, version: "580.65.06"}
`
	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	if len(set.Drivers) != 1 || len(set.Images) != 0 {
		t.Errorf("drivers = %+v, images = %v, want one driver and no images", set.Drivers, set.Images)
	}
}

func TestExtractImagesFromYAML_CyclesEnd(t *testing.T) {
	for _, tt := range []struct {
		name, doc string
		want      map[string]string
	}{
		{"alias back into an ancestor", "a: &a\n  b: *a\n  image: example.com/a:1\n",
			map[string]string{"document:a.image": "example.com/a:1"}},
		{"merge of an ancestor", "a: &a\n  b:\n    <<: *a\n    image: example.com/a:1\n",
			map[string]string{"document:a.b.image": "example.com/a:1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !maps.Equal(sites, tt.want) {
				t.Errorf("sites = %v, want %v", sites, tt.want)
			}
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil || !slices.Equal(set.Images, []string{"example.com/a:1"}) {
				t.Errorf("ExtractImageSetFromYAML() = %v, %v, want example.com/a:1 and no error", set.Images, err)
			}
		})
	}
}

func TestExtractImageSetFromYAML_InheritedDisabledDriverDisablesSidecars(t *testing.T) {
	const sidecars = `  gds:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: "2.26.6"
  gdrcopy:
    enabled: true
    repository: nvcr.io/nvidia/cloud-native
    image: gdrdrv
    version: "v2.5"
`
	head := "apiVersion: nvidia.com/v1\nkind: ClusterPolicy\nmetadata: {name: c}\n"
	for _, tt := range []struct{ name, doc string }{
		{"spec inherits the driver", head + "spec:\n  <<: {driver: {enabled: false}}\n" + sidecars},
		{"the policy inherits spec", head + "<<:\n spec:\n  driver: {enabled: false}\n" + sidecars},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if len(set.Drivers) != 2 {
				t.Fatalf("drivers = %+v, want gds and gdrcopy", set.Drivers)
			}
			for _, d := range set.Drivers {
				if !d.Disabled {
					t.Errorf("driver %s = %+v, want Disabled, since spec.driver.enabled is false", d.Site, d)
				}
			}
		})
	}
}

func TestExtractImageSitesFromYAML_EmptyMergeTargetsCountAsAliasVisits(t *testing.T) {
	var b strings.Builder
	b.WriteString("m0: &m0 {}\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&b, "m%d: &m%d {<<: [*m%d, *m%d]}\n", i, i, i-1, i-1)
	}
	b.WriteString("use: {<<: *m12, image: example.com/a:1}\n")
	_, sites, _, err := extractImages([]byte(b.String()), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
	if set, err := ExtractImageSetFromYAML([]byte(b.String())); err != nil || len(set.Images) != 1 {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want one image and no error, as it keeps no budget", set.Images, err)
	}
}

func TestExtractImageSetFromYAML_InheritedKindDispatchesDrivers(t *testing.T) {
	doc := `<<: {apiVersion: nvidia.com/v1, kind: ClusterPolicy}
metadata: {name: c}
spec:
  driver: {enabled: false, repository: nvcr.io/nvidia, image: driver, version: "580.65.06"}
`
	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	if len(set.Drivers) != 1 || len(set.Images) != 0 || !set.Drivers[0].Disabled {
		t.Errorf("drivers = %+v, images = %v, want one disabled driver and no images", set.Drivers, set.Images)
	}
}

func TestExtractImageSetFromYAML_AliasedDriverFlagKey(t *testing.T) {
	doc := `apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata: {name: c}
keys: [&en enabled]
spec:
  driver: {repository: nvcr.io/nvidia, image: driver, version: "580.65.06"}
  gds:
    <<:
      *en : false
    repository: nvcr.io/nvidia/cloud-native
    image: nvidia-fs
    version: "2.26.6"
`
	set, err := ExtractImageSetFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
	}
	disabled := map[string]bool{}
	for _, d := range set.Drivers {
		disabled[d.Site] = d.Disabled
	}
	if want := map[string]bool{"driver": false, "gds": true}; !maps.Equal(disabled, want) {
		t.Errorf("disabled by site = %v, want %v", disabled, want)
	}
}

func TestExtractImagesFromYAML_ListItemDispatchesDrivers(t *testing.T) {
	policy := `apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata: {name: c}
spec:
  driver: {enabled: false, repository: nvcr.io/nvidia, image: driver, version: "580.65.06"}
  gds: {enabled: true, repository: nvcr.io/nvidia/cloud-native, image: nvidia-fs, version: "2.26.6"}
`
	pod := "{apiVersion: v1, kind: Pod, metadata: {name: p}, spec: {containers: [{name: a, image: example.com/a:1}]}}"
	list := func(items ...string) string {
		var b strings.Builder
		b.WriteString("apiVersion: v1\nkind: List\nmetadata: {}\nitems:\n")
		for _, item := range items {
			b.WriteString("  - " + strings.ReplaceAll(strings.TrimSuffix(item, "\n"), "\n", "\n    ") + "\n")
		}
		return b.String()
	}
	for _, tt := range []struct{ name, doc string }{
		{"in a List", list(policy, pod)},
		{"in a List inside a List", list(list(policy), pod)},
		{"in a List without metadata inside a List", regexp.MustCompile(`(?m)^ *metadata: \{\}\n`).ReplaceAllString(list(list(policy), pod), "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if len(set.Drivers) != 2 {
				t.Fatalf("drivers = %+v, want the policy's driver and gds", set.Drivers)
			}
			for _, d := range set.Drivers {
				if !d.Disabled {
					t.Errorf("driver %s = %+v, want Disabled, since spec.driver.enabled is false", d.Site, d)
				}
			}
			if want := []string{"example.com/a:1"}; !slices.Equal(set.Images, want) {
				t.Errorf("images = %v, want %v from the Pod", set.Images, want)
			}
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if want := map[string]string{"v1 Pod p:spec.containers[a].image": "example.com/a:1"}; !maps.Equal(sites, want) {
				t.Errorf("sites = %v, want %v", sites, want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_SharedSequenceDecodeCountsAsAliasVisits(t *testing.T) {
	doc := func(imageKey string) []byte {
		return []byte("seq: &s [" + strings.TrimSuffix(strings.Repeat("a, ", 100), ", ") + "]\n" +
			"c0: {" + imageKey + ": example.com/a:1, args: *s}\n" +
			"c1: {" + imageKey + ": example.com/a:1, args: *s}\n")
	}
	visits := func(imageKey string) int64 {
		budget := newSiteBudget()
		if _, _, _, err := extractImages(doc(imageKey), budget, false); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.aliasVisits
	}
	if got := visits("image") - visits("name"); got != 100 {
		t.Errorf("decode visits = %d, want 100, one per element for the second container's decode of the shared args", got)
	}
	// The first container's walk of the args visits 102 nodes, the alias and
	// its list, and the second container's decode takes the count past 150
	// before its own walk.
	budget := &siteBudget{limit: 1 << 20, aliasLimit: 150}
	_, sites, _, err := extractImages(doc("image"), budget, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 150")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
	if budget.aliasVisits != 202 {
		t.Errorf("alias visits = %d, want 202, stopping at the decode", budget.aliasVisits)
	}
}

func TestExtractImagesFromYAML_AliasedDescriptorKey(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	doc := []byte("keys: [&pin digest]\nimage: {repository: example.com/a, tag: v1, *pin : \"" + digest + "\"}\n")
	want := "example.com/a:v1@" + digest
	sites, err := ExtractImageSitesFromYAML(doc)
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !maps.Equal(sites, map[string]string{"document:image": want}) {
		t.Errorf("sites = %v, want document:image = %s", sites, want)
	}
	set, err := ExtractImageSetFromYAML(doc)
	if err != nil || !slices.Equal(set.Images, []string{want}) {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want %s and no error", set.Images, err, want)
	}
}

func TestExtractImageSitesFromYAML_IgnoredEmbeddedDocumentReleasesBytes(t *testing.T) {
	doc := func(embedded string) []byte {
		return []byte("data:\n  doc: " + embedded + "\nspec:\n  image: example.com/b:1\n")
	}
	plain := newSiteBudget()
	if _, _, _, err := extractImages(doc("x"), plain, true); err != nil {
		t.Fatalf("extractImages() error = %v", err)
	}
	embedded := newSiteBudget()
	if _, _, _, err := extractImages([]byte("image: example.com/a:1\n"), embedded, true); err != nil {
		t.Fatalf("extractImages() error = %v", err)
	}
	// Fits the embedded sites, or the outer ones, but not both.
	budget := &siteBudget{limit: plain.used + embedded.used - 1, aliasLimit: plain.aliasLimit}
	_, sites, _, err := extractImages(doc("|\n    image: example.com/a:1\n    ---\n    [unclosed"), budget, true)
	if err != nil {
		t.Fatalf("extractImages() error = %v, want the unparsed document's bytes released", err)
	}
	if want := map[string]string{"document:spec.image": "example.com/b:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesFromYAML_ClaimedKeysCountTowardBytes(t *testing.T) {
	doc := "e: &e {name: " + strings.Repeat("n", 1<<10) + "}\nl: [" +
		strings.TrimSuffix(strings.Repeat("*e, ", 200), ", ") + "]\n"
	_, sites, _, err := extractImages([]byte(doc), &siteBudget{limit: 1 << 16, aliasLimit: 1 << 20}, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "image sites exceed")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
}

func TestExtractImagesFromYAML_SequenceAliasCycle(t *testing.T) {
	doc := []byte("l: &l [{image: example.com/a:1}, *l]\n")
	sites, err := ExtractImageSitesFromYAML(doc)
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{"document:l[0].image": "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
	set, err := ExtractImageSetFromYAML(doc)
	if err != nil || !slices.Equal(set.Images, []string{"example.com/a:1"}) {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want example.com/a:1 and no error", set.Images, err)
	}
}

func TestExtractImageSitesFromYAML_OwnKeyAfterMergeWins(t *testing.T) {
	sites, err := ExtractImageSitesFromYAML([]byte("<<: {kind: B}\nkind: A\nmetadata: {name: n}\nimage: example.com/a:1\n"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{`"" A n:image`: "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesFromYAML_NestedItemsKeepTheirPath(t *testing.T) {
	doc := `apiVersion: v1
kind: List
items: []
other:
  items:
    - {apiVersion: v1, kind: Pod, metadata: {name: p}, image: example.com/a:1}
`
	sites, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{`v1 List:other.items[object="v1 Pod p"].image`: "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesFromYAML_ObjectIdentity(t *testing.T) {
	for _, tt := range []struct{ name, object, want string }{
		{"name only", "{apiVersion: v1, kind: Pod, metadata: {name: worker}", "v1 Pod worker"},
		{"namespace only", "{apiVersion: v1, kind: Pod, metadata: {namespace: worker, generateName: worker-}", "v1 Pod worker/"},
		{"namespace and name", "{apiVersion: v1, kind: Pod, metadata: {namespace: ns, name: worker}", "v1 Pod ns/worker"},
		{"no kind", "{apiVersion: v1, metadata: {name: j}", `v1 "" j`},
		{"a space in the kind", `{apiVersion: v1, kind: "a b", metadata: {name: n}`, `"v1" "a b" "" "n"`},
		{"a slash in the name", "{apiVersion: v1, kind: Pod, metadata: {name: a/b}", `"v1" "Pod" "" "a/b"`},
		{"a slash in the kind", "{apiVersion: v1, kind: a/b, metadata: {name: n}", `"v1" "a/b" "" "n"`},
		{"an alias key that resolves to kind", "{apiVersion: v1, keys: [&k kind], *k : Pod, metadata: {name: p}", "v1 Pod p"},
		{"an alias key whose anchor is named kind", "{apiVersion: v1, kind: Pod, metadata: {name: p}, anchors: {&kind other: 0}, *kind : Secret", "v1 Pod p"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.object + ", image: example.com/a:1}\n"))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if want := map[string]string{tt.want + ":image": "example.com/a:1"}; !maps.Equal(sites, want) {
				t.Errorf("sites = %v, want %v", sites, want)
			}
		})
	}
}

func TestExtractImageSitesWithListsFromYAML_WideListKeepsItsSiteOnce(t *testing.T) {
	var b strings.Builder
	b.WriteString(strings.Repeat("k", 1<<10) + ":\n")
	for i := range 200 {
		fmt.Fprintf(&b, "  - {name: e%d}\n", i)
	}
	if _, _, _, err := extractImages([]byte(b.String()), &siteBudget{limit: 1 << 16, aliasLimit: 1 << 20}, true); err != nil {
		t.Errorf("extractImages() error = %v, want the list's 1 KiB site not copied per element", err)
	}
}

func TestExtractImageSitesWithListsFromYAML_ListSitesShareTheSitesBytes(t *testing.T) {
	key := strings.Repeat("k", 1<<10)
	doc := "{image: example.com/a:1}"
	for range 20 {
		doc = "{" + key + ": [" + doc + "]}"
	}
	sites, lists, err := ExtractImageSitesWithListsFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesWithListsFromYAML() error = %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("sites = %v, want one", sites)
	}
	for site := range sites {
		if len(lists[site]) != 20 {
			t.Fatalf("lists[%q] has %d lists, want 20", site, len(lists[site]))
		}
		// A list's site is the start of the site it places, so it holds no
		// bytes of its own however deep the site is.
		for i, l := range lists[site] {
			if !strings.HasPrefix(site, l) || unsafe.StringData(l) != unsafe.StringData(site) {
				t.Errorf("list %d of the site is a copy, want a prefix that shares the site's bytes", i)
			}
		}
	}
}

func TestExtractImageSitesWithListsFromYAML_ListSitesShareTheSitesBytesEverywhere(t *testing.T) {
	key := strings.Repeat("k", 1<<10)
	nested := "{image: example.com/a:1}"
	for range 20 {
		nested = "{" + key + ": [" + nested + "]}"
	}
	for _, tt := range []struct {
		name, doc string
		lists     int
	}{
		{"a list in embedded YAML", key + ": |\n  " + nested + "\n", 20},
		{"an image passed by position", "{" + key + ": {image: example.com/op:1, args: [example.com/a:1]}}", 1},
		{"an image passed under a repeated flag", "{" + key + ": {image: example.com/op:1, args: [--x=example.com/a:1, --x=example.com/b:1]}}", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, lists, err := ExtractImageSitesWithListsFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesWithListsFromYAML() error = %v", err)
			}
			for site, img := range sites {
				if img == "example.com/op:1" {
					continue
				}
				if len(lists[site]) != tt.lists {
					t.Fatalf("lists[%q] has %d lists, want %d", site, len(lists[site]), tt.lists)
				}
				for i, l := range lists[site] {
					if !strings.HasPrefix(site, l) || unsafe.StringData(l) != unsafe.StringData(site) {
						t.Errorf("list %d of %s is a copy, want a prefix that shares the site's bytes", i, img)
					}
				}
			}
		})
	}
}

func TestExtractImageSitesWithListsFromYAML_ListSiteChargedOnce(t *testing.T) {
	key := strings.Repeat("k", 1<<10)
	doc := "[" + strings.TrimSuffix(strings.Repeat("{image: example.com/a:1}, ", 400), ", ") + "]"
	for range 20 {
		doc = "{" + key + ": [" + doc + "]}"
	}
	// Each of the 400 sites is about 20 KiB. Charging every list again for
	// each site it places would count more than the 64 MiB budget.
	sites, _, err := ExtractImageSitesWithListsFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesWithListsFromYAML() error = %v, want each list's site charged once", err)
	}
	if len(sites) != 400 {
		t.Errorf("sites = %d, want 400", len(sites))
	}
}

func TestExtractImageSitesWithListsFromYAML_GroupLabelsCountTowardBytes(t *testing.T) {
	doc := func(second string) []byte {
		return []byte("kind: Job\nmetadata: {name: j}\nimage: example.com/a:1\n---\n" +
			"kind: Job\nmetadata: {name: " + second + "}\nimage: example.com/b:1\n")
	}
	used := func(second string) int64 {
		budget := newSiteBudget()
		if _, _, _, err := extractImages(doc(second), budget, true); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.used
	}
	// A shared identity gives the second document "#2" in its key, its site
	// and its site's group token, keeps one documents group instead of two,
	// and makes that group's label.
	shared, distinct := used("j"), used("k")
	label := `documents "\"\" Job j"`
	if want := int64(len(label) + 3*len("#2") - len("documents\x00"+`"" Job k`)); shared-distinct != want {
		t.Errorf("shared identity charges %d more bytes, want %d", shared-distinct, want)
	}
	budget := &siteBudget{limit: shared - 1, aliasLimit: newSiteBudget().aliasLimit}
	_, sites, _, err := extractImages(doc("j"), budget, true)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "image sites exceed")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
	t.Run("in embedded YAML", func(t *testing.T) {
		key := strings.Repeat("k", 1<<10)
		embedded := func(second string) int64 {
			inner := strings.ReplaceAll(strings.TrimSuffix(string(doc(second)), "\n"), "\n", "\n  ")
			budget := newSiteBudget()
			if _, _, _, err := extractImages([]byte(key+": |\n  "+inner+"\n"), budget, true); err != nil {
				t.Fatalf("extractImages() error = %v", err)
			}
			return budget.used
		}
		// Each of the two sites copies the label under the outer site.
		copied := int64(2 * len("document:"+key+"|"+label))
		if got := embedded("j") - embedded("k"); got < copied {
			t.Errorf("shared identity charges %d more bytes, want at least %d for the copied labels", got, copied)
		}
	})
}

func TestExtractImageSitesFromYAML_EmbeddedSiteChargedOnce(t *testing.T) {
	budget := newSiteBudget()
	if _, _, _, err := extractImages([]byte("data:\n  doc: |\n    image: example.com/a:1\n"), budget, false); err != nil {
		t.Fatalf("extractImages() error = %v", err)
	}
	if want := int64(len("document") + len("document:data.doc|document:image") + len("example.com/a:1")); budget.used != want {
		t.Errorf("budget used = %d, want %d, the outer document and the embedded site under the outer site", budget.used, want)
	}
}

func TestExtractImageSitesFromYAML_ListItemContext(t *testing.T) {
	pod := "{apiVersion: v1, kind: Pod, metadata: {name: p}, image: example.com/a:1}"
	for _, tt := range []struct {
		name, doc string
		want      map[string]string
	}{
		{
			name: "items of a named item keep its path",
			doc:  "apiVersion: v1\nkind: List\nitems:\n  - {apiVersion: v1, kind: Foo, metadata: {name: f}, items: [" + pod + "]}\n",
			want: map[string]string{`v1 Foo f:items[object="v1 Pod p"].image`: "example.com/a:1"},
		},
		{
			name: "a List item reused after its List keeps the reuse's path",
			doc: "apiVersion: v1\nkind: List\nitems:\n  - &inner {apiVersion: v1, kind: List, metadata: {}, items: [" + pod + "]}\n" +
				"other: *inner\n",
			want: map[string]string{
				"v1 Pod p:image": "example.com/a:1",
				`v1 List:other.items[object="v1 Pod p"].image`: "example.com/a:1",
			},
		},
		{
			name: "a List item whose items repeat its List's, reused after its List, keeps the reuse's path",
			doc: "apiVersion: v1\nkind: List\nitems: &s\n  - " + pod + "\n  - &inner {apiVersion: v1, kind: List, metadata: {}, items: *s}\n" +
				"other: *inner\n",
			want: map[string]string{
				"v1 Pod p:image": "example.com/a:1",
				`v1 List:other.items[object="v1 Pod p"].image`: "example.com/a:1",
			},
		},
		{
			name: "a document that is an alias of an earlier List walks its items as objects",
			doc:  "--- &l\napiVersion: v1\nkind: List\nitems: [" + pod + "]\n--- *l\n",
			want: map[string]string{"v1 Pod p:image": "example.com/a:1", "v1 Pod p#2:image": "example.com/a:1"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !maps.Equal(sites, tt.want) {
				t.Errorf("sites = %v, want %v", sites, tt.want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_MergeWorkCountsAsAliasVisits(t *testing.T) {
	chain := func(m0 string) string {
		var b strings.Builder
		b.WriteString("m0: &m0 " + m0 + "\n")
		for i := 1; i <= 6; i++ {
			fmt.Fprintf(&b, "m%d: &m%d {<<: [*m%d, *m%d]}\n", i, i, i-1, i-1)
		}
		return b.String() + "use: {<<: *m6, image: example.com/a:1}\n"
	}
	tree := func(leaf string) string {
		var b strings.Builder
		b.WriteString("a0: &a0 " + leaf + "\n")
		for i := 1; i <= 6; i++ {
			fmt.Fprintf(&b, "a%d: &a%d [*a%d, *a%d]\n", i, i, i-1, i-1)
		}
		return b.String() + "image: example.com/a:1\n"
	}
	for _, tt := range []struct{ name, doc string }{
		{"merge targets that are not mappings", chain("{<<: [" + strings.TrimSuffix(strings.Repeat("x, ", 100), ", ") + "]}")},
		{"own keys of a merging mapping walked inside an alias", tree("{<<: {}, " + strings.TrimSuffix(strings.Repeat("k: 0, ", 100), ", ") + "}")},
		{"merge keys with no targets", chain("{" + strings.TrimSuffix(strings.Repeat("<<: [], ", 100), ", ") + "}")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, sites, _, err := extractImages([]byte(tt.doc), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
			if sites != nil {
				t.Errorf("sites = %d entries, want nil with the error", len(sites))
			}
		})
	}
}

func TestExtractImageSitesFromYAML_AliasedMergingMappingCountsOwnKeys(t *testing.T) {
	visits := func(keys int) int64 {
		var leaf strings.Builder
		leaf.WriteString("{<<: {}")
		for i := range keys {
			fmt.Fprintf(&leaf, ", k%d: 0", i)
		}
		leaf.WriteString("}")
		budget := newSiteBudget()
		if _, _, _, err := extractImages([]byte("a: &a "+leaf.String()+"\nb: *a\n"), budget, false); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.aliasVisits
	}
	// Through the alias, each own key counts its key and value as the walk
	// visits them, and the key again as the merge reads it.
	if got := visits(100) - visits(0); got != 300 {
		t.Errorf("100 own keys charge %d visits, want 300", got)
	}
}

func TestExtractImageSitesFromYAML_SharedEnvListCountsReads(t *testing.T) {
	visits := func(first, value string) int64 {
		env := "e: &e [{name: A, value: " + first + "}" + strings.Repeat(", {name: B, value: "+value+"}", 100) + "]\n"
		doc := env + "c1: {image: example.com/a:1, env: *e}\nc2: {image: example.com/b:1, env: *e}\n"
		budget := newSiteBudget()
		if _, _, _, err := extractImages([]byte(doc), budget, false); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.aliasVisits
	}
	// The second container to read the list counts each entry's reference.
	if got := visits("example.com/h:1", "$(A)") - visits("example.com/h:1", "x(A)"); got != 100 {
		t.Errorf("100 references in a shared env list charge %d visits, want 100", got)
	}
	// A list holding no image is not checked for shadowing, so nothing reads them.
	if got := visits("x", "$(A)") - visits("x", "x(A)"); got != 0 {
		t.Errorf("100 references in a shared env list with no image charge %d visits, want 0", got)
	}
}

func TestExtractImageSitesFromYAML_EmbeddedDocumentReadOnce(t *testing.T) {
	inner := "a: &a [" + strings.TrimSuffix(strings.Repeat("x, ", 10), ", ") + "]\n" +
		"b: [" + strings.TrimSuffix(strings.Repeat("*a, ", 10), ", ") + "]\n" +
		"image: example.com/a:1\n"
	doc := "s: &s |\n  " + strings.ReplaceAll(strings.TrimSuffix(inner, "\n"), "\n", "\n  ") + "\n" +
		"use: [" + strings.TrimSuffix(strings.Repeat("*s, ", 20), ", ") + "]\n"
	// One read of the embedded document visits 110 nodes through its aliases,
	// so reading it again for each of the 20 aliases to it passes the limit.
	_, sites, _, err := extractImages([]byte(doc), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
	if err != nil {
		t.Fatalf("extractImages() error = %v, want the embedded document read once", err)
	}
	if len(sites) != 21 || sites["document:use[19]|document:image"] != "example.com/a:1" {
		t.Errorf("sites = %v, want the embedded image under s and under each of the 20 aliases", sites)
	}
}

func TestExtractImageSitesFromYAML_EnvEntryPastBudgetStops(t *testing.T) {
	var b strings.Builder
	b.WriteString("big: &big {")
	for i := range 50 {
		fmt.Fprintf(&b, "k%d: v, ", i)
	}
	b.WriteString("z: v}\nc:\n  image: example.com/op:1\n  env:\n")
	for i := range 10 {
		fmt.Fprintf(&b, "    - {<<: *big, name: E%d, value: example.com/a:1}\n", i)
	}
	budget := &siteBudget{limit: 1 << 20, aliasLimit: 100}
	_, sites, _, err := extractImages([]byte(b.String()), budget, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 100")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
	if budget.aliasVisits != 101 {
		t.Errorf("alias visits = %d, want 101, stopping at the env entry that crosses the limit", budget.aliasVisits)
	}
}

func TestExtractImageSitesFromYAML_MergeValueIsNotAMergeKey(t *testing.T) {
	sites, err := ExtractImageSitesFromYAML([]byte("{op: <<, a: {image: example.com/a:1}, a: {image: example.com/b:1}}\n"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{"document:a.image": "example.com/a:1", "document:a.image#2": "example.com/b:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v, every entry of a mapping with no merge key", sites, want)
	}
}

func TestExtractImageSitesFromYAML_AliasOfMergeKeyIsAStringKey(t *testing.T) {
	tests := []struct {
		name, doc string
		want      map[string]string
	}{
		{
			name: "in an object's identity",
			doc:  "apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nanchors: {&m <<: {}}\n*m : {kind: Secret}\nspec: {containers: [{name: c, image: example.com/a:1}]}\n",
			want: map[string]string{"v1 Pod p:spec.containers[c].image": "example.com/a:1"},
		},
		{
			name: "in a walked mapping",
			doc:  "anchors: {&m <<: {}}\na: {*m : {image: example.com/a:1}}\n",
			want: map[string]string{`document:a["<<"].image`: "example.com/a:1"},
		},
		{
			name: "in a walked mapping that also merges",
			doc:  "anchors: {&m <<: {}}\na: {<<: {}, *m : {image: example.com/a:1}}\n",
			want: map[string]string{`document:a["<<"].image`: "example.com/a:1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !maps.Equal(sites, tt.want) {
				t.Errorf("sites = %v, want %v", sites, tt.want)
			}
		})
	}
	t.Run("counts as any alias key", func(t *testing.T) {
		visits := func(key string) int64 {
			budget := newSiteBudget()
			doc := "anchors: {&m <<: {}, &x x: {}}\na: {" + key + " : 0}\n"
			if _, _, _, err := extractImages([]byte(doc), budget, false); err != nil {
				t.Fatalf("extractImages() error = %v", err)
			}
			return budget.aliasVisits
		}
		if merge, plain := visits("*m"), visits("*x"); merge != plain {
			t.Errorf("an alias of a merge key charges %d visits, want %d, as an alias of a plain key", merge, plain)
		}
	})
}

func TestExtractImageSitesFromYAML_CyclicListItemsReuseKeepsPath(t *testing.T) {
	doc := `apiVersion: v1
kind: List
items: &s
  - {apiVersion: v1, kind: List, metadata: {}, items: *s, image: example.com/a:1}
after: *s
`
	sites, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{
		"v1 List#2:image":                       "example.com/a:1",
		`v1 List:after[object="v1 List"].image`: "example.com/a:1",
	}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesFromYAML_AliasedValuesReadOnce(t *testing.T) {
	base := "base: &base {" + strings.TrimSuffix(strings.Repeat("k: 0, ", 10), ", ") + "}\n"
	visits := func(doc string) int64 {
		budget := newSiteBudget()
		if _, _, _, err := extractImages([]byte(doc), budget, false); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.aliasVisits
	}
	// Reading the merged mapping once descends into base and inherits its 10
	// keys, 11 visits, so a second read for the second alias would double it.
	for _, tt := range []struct{ name, read, skip string }{
		{
			name: "a structured descriptor",
			read: base + "d: &d {<<: *base, repository: example.com/a, tag: \"1\"}\nm1: {image: *d}\nm2: {image: *d}\n",
			skip: base + "d: &d {<<: *base, repository: example.com/a, tag: \"1\"}\nm1: {other: *d}\nm2: {other: *d}\n",
		},
		{
			name: "an env entry",
			read: base + "e: &e {<<: *base, name: N, value: example.com/a:1}\nc: {image: example.com/op:1, env: [*e, *e]}\n",
			skip: base + "e: &e {<<: *base, name: N, value: example.com/a:1}\nc: {name: example.com/op:1, env: [*e, *e]}\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := visits(tt.read) - visits(tt.skip); got != 11 {
				t.Errorf("reading it charges %d visits, want 11, one read for both aliases", got)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_AliasedScalarCountsItsLength(t *testing.T) {
	long := "s: &s " + strings.Repeat("a", 100*aliasScalarBytes) + "\n"
	short := "s: &s " + strings.Repeat("a", aliasScalarBytes) + "\n"
	list := "l: [" + strings.TrimSuffix(strings.Repeat("*s, ", 20), ", ") + "]\n"
	mappings := func(entry string) string {
		var b strings.Builder
		for i := range 20 {
			fmt.Fprintf(&b, "m%d: {%s}\n", i, entry)
		}
		return b.String()
	}
	// Each of the 20 uses of the long scalar counts 101 visits, and of the
	// short one 2.
	for _, tt := range []struct {
		name, doc string
		wantErr   bool
	}{
		{"list elements", long + list, true},
		{"mapping keys", long + mappings("*s : 0"), true},
		{"mapping values", long + mappings("image: *s"), true},
		{"alias keys of one merging mapping", long + "m: {<<: {}, " + strings.TrimSuffix(strings.Repeat("*s : 0, ", 20), ", ") + "}\n", true},
		{"scalars of an aliased mapping", "b: &b {image: " + strings.Repeat("a", 100*aliasScalarBytes) + "}\n" + strings.ReplaceAll(list, "*s", "*b"), true},
		{"scalars of a merged mapping", "b: &b {image: " + strings.Repeat("a", 100*aliasScalarBytes) + "}\n" + mappings("<<: *b"), true},
		{"keys of a merged mapping", "b: &b\n  ? " + strings.Repeat("a", 100*aliasScalarBytes) + "\n  : 0\n" + mappings("<<: *b"), true},
		{"keys of an aliased mapping", "b: &b\n  ? " + strings.Repeat("a", 100*aliasScalarBytes) + "\n  : 0\n" + strings.ReplaceAll(list, "*s", "*b"), true},
		{"short list elements", short + list, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, sites, _, err := extractImages([]byte(tt.doc), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
			if !tt.wantErr {
				if err != nil || sites == nil {
					t.Errorf("extractImages() = %v, %v, want sites and no error", sites, err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
		})
	}
}

func TestExtractImageSitesFromYAML_IdentityMergesCountAsAliasVisits(t *testing.T) {
	var b strings.Builder
	b.WriteString("s: &s [&e {}" + strings.Repeat(", *e", 9) + "]\n")
	for i := range 10 {
		fmt.Fprintf(&b, "m%d: &m%d {<<: *s}\n", i, i)
	}
	merges := "<<: [*m0, *m1, *m2, *m3, *m4, *m5, *m6, *m7, *m8, *m9]\n"
	visits := func(doc string) int64 {
		budget := newSiteBudget()
		if _, _, _, err := extractImages([]byte(doc), budget, false); err != nil {
			t.Fatalf("extractImages() error = %v", err)
		}
		return budget.aliasVisits
	}
	// Reading the document's kind, metadata and apiVersion each walks its 10
	// merge targets and their 10 targets each, 110 visits per field.
	if got := visits(b.String()+merges) - visits(b.String()+"x: {"+strings.TrimSuffix(merges, "\n")+"}\n"); got != 330 {
		t.Errorf("reading the identity charges %d visits, want 330", got)
	}
}

func TestExtractImageSitesFromYAML_AliasedEnvReadsCountBeforeShadowing(t *testing.T) {
	var refs strings.Builder
	for i := range 100 {
		fmt.Fprintf(&refs, "$(v%d)", i)
	}
	doc := "e: &e {name: X, value: \"" + refs.String() + "\"}\nc:\n  image: example.com/op:1\n  env: [" +
		strings.TrimSuffix(strings.Repeat("*e, ", 20), ", ") + ", {name: I, value: example.com/a:1}]\n"
	// Walking the 20 aliases visits about 120 nodes, so only the 2,000
	// references read before shadowing pass the limit.
	_, sites, _, err := extractImages([]byte(doc), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
}

func TestExtractImageSitesFromYAML_SharedEnvValueReadsCount(t *testing.T) {
	var refs strings.Builder
	for i := range 100 {
		fmt.Fprintf(&refs, "$(v%d)", i)
	}
	doc := "big: &big \"" + refs.String() + "\"\nc:\n  image: example.com/op:1\n  env: [" +
		strings.Repeat("{name: X, value: *big}, ", 20) + "{name: I, value: example.com/a:1}]\n"
	// The value is read once, and each of the 19 entries that reuse it counts
	// its 100 references before shadowing reads them.
	_, sites, _, err := extractImages([]byte(doc), &siteBudget{limit: 1 << 20, aliasLimit: 1000}, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
	if sites != nil {
		t.Errorf("sites = %v, want nil with the error", sites)
	}
}

func TestExtractImageSitesFromYAML_PlainMultilineTextIsNotNested(t *testing.T) {
	doc := "kind: ConfigMap\nmetadata: {name: cm}\ndata:\n" +
		"  a.conf: |\n    FOO=1\n" + strings.Repeat("\n", 2*defaults.MaxImageSiteEmbeddedDepth) + "    BAR=2\n" +
		"  b.tmpl: |\n    x\n" + strings.Repeat("    {{ .y }}\n", 2*defaults.MaxImageSiteEmbeddedDepth) + "    z\n" +
		"image: example.com/a:1\n"
	sites, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v, want blank lines in text not read as nested YAML", err)
	}
	if want := map[string]string{`"" ConfigMap cm:image`: "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesWithListsFromYAML_NameRepeatedWithoutAnImage(t *testing.T) {
	for _, tt := range []struct{ name, field, site, list string }{
		{
			name:  "a flag",
			field: "args: [--img=x, --img=example.com/a:1]",
			site:  "document:containers[app].args[--img]#2",
			list:  "document:containers[app].args[--img]",
		},
		{
			name:  "an env name read before it is replaced",
			field: "env: [{name: IMG, value: x}, {name: USE, value: $(IMG)}, {name: IMG, value: example.com/a:1}]",
			site:  "document:containers[app].env[IMG]#2",
			list:  "document:containers[app].env[IMG]",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, lists, err := ExtractImageSitesWithListsFromYAML([]byte("containers: [{name: app, image: example.com/op:1, " + tt.field + "}]\n"))
			if err != nil {
				t.Fatalf("ExtractImageSitesWithListsFromYAML() error = %v", err)
			}
			if sites[tt.site] != "example.com/a:1" {
				t.Fatalf("sites = %v, want %s", sites, tt.site)
			}
			if want := []string{tt.list}; !slices.Equal(lists[tt.site], want) {
				t.Errorf("lists[%s] = %v, want %v, since only its occurrence tells it apart", tt.site, lists[tt.site], want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_RepeatedEnvKeyReadsTheLast(t *testing.T) {
	sites, err := ExtractImageSitesFromYAML([]byte("containers: [{name: m, image: example.com/m:1, " +
		"env: [{name: A, value: example.com/a:1, value: example.com/b:1}]}]\n"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if got := sites["document:containers[m].env[A]"]; got != "example.com/b:1" {
		t.Errorf("env[A] = %q, want example.com/b:1, the last value as Kubernetes reads it", got)
	}
}

func TestExtractImagesFromYAML_EmbeddedDepth(t *testing.T) {
	nest := func(depth int, beside string) []byte {
		doc := "image: example.com/a:1\n" + beside
		for range depth {
			doc = "d: |\n" + "  " + strings.ReplaceAll(strings.TrimSuffix(doc, "\n"), "\n", "\n  ") + "\n"
		}
		return []byte(doc)
	}
	// Text at the limit that holds no document to walk is not nested YAML.
	for _, beside := range []string{"", "note: |\n  line one\n  line two\n", "note: |\n  a: [b\n  c\n"} {
		sites, err := ExtractImageSitesFromYAML(nest(defaults.MaxImageSiteEmbeddedDepth, beside))
		if err != nil || !slices.Equal(slices.Collect(maps.Values(sites)), []string{"example.com/a:1"}) {
			t.Errorf("ExtractImageSitesFromYAML() at the depth limit beside %q = %v, %v, want the image", beside, sites, err)
		}
	}
	_, err := ExtractImageSitesFromYAML(nest(defaults.MaxImageSiteEmbeddedDepth+1, ""))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "nests more than")
	// Text at the limit is nested YAML when any of its documents is walked.
	for _, beside := range []string{"note: |\n  prose\n  ---\n  a: 1\n", "note: |\n  a: 1\n  ---\n  b: [c\n"} {
		_, err = ExtractImageSitesFromYAML(nest(defaults.MaxImageSiteEmbeddedDepth, beside))
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "nests more than")
	}
	set, err := ExtractImageSetFromYAML(nest(defaults.MaxImageSiteEmbeddedDepth+1, ""))
	if err != nil || !slices.Equal(set.Images, []string{"example.com/a:1"}) {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want the image, as it keeps no budget", set.Images, err)
	}
}

func TestExtractImageSitesFromYAML_UnnamedEnvEntries(t *testing.T) {
	for _, tt := range []struct{ name, env string }{
		{"names that do not decode", "[{name: [A], value: example.com/a:1}, {name: [B], value: example.com/b:1}]"},
		{"no names", "[{value: example.com/a:1, valueFrom: {}}, {value: example.com/b:1, valueFrom: {}}]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte("containers: [{name: m, image: example.com/m:1, env: " + tt.env + "}]\n"))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			want := map[string]string{
				"document:containers[m].image":  "example.com/m:1",
				"document:containers[m].env[0]": "example.com/a:1",
				"document:containers[m].env[1]": "example.com/b:1",
			}
			if !maps.Equal(sites, want) {
				t.Errorf("sites = %v, want %v", sites, want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_SelfMergingDocument(t *testing.T) {
	doc := []byte("&self\nkind: Job\nmetadata: {name: j}\n<<: *self\nimage: example.com/a:1\n")
	sites, err := ExtractImageSitesFromYAML(doc)
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{`"" Job j:image`: "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
	set, err := ExtractImageSetFromYAML(doc)
	if err != nil || !slices.Equal(set.Images, []string{"example.com/a:1"}) {
		t.Errorf("ExtractImageSetFromYAML() = %v, %v, want example.com/a:1 and no error", set.Images, err)
	}
}

func TestExtractImageSitesFromYAML_EarlierMergeTargetWins(t *testing.T) {
	sites, err := ExtractImageSitesFromYAML([]byte("<<: [{kind: A}, {kind: B}]\nmetadata: {name: n}\nimage: example.com/a:1\n"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if want := map[string]string{`"" A n:image`: "example.com/a:1"}; !maps.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestExtractImageSitesFromYAML_BudgetCountsSitesListsAndGroups(t *testing.T) {
	doc := []byte("containers:\n  - image: example.com/a:1\n")
	site, image, list := "document:containers[0].image", "example.com/a:1", "document:containers"
	// The document's key, the list element's key and the site's key are each
	// charged once, with the image.
	sitesOnly := int64(len("document") + len("[0]") + len(site) + len(image))
	// Each group keeps its token, with a short scope token for the list's
	// elements, and makes its label only when a site it places is claimed
	// more than once, which none here is.
	tokens := len("documents\x00document") + len("list 0\x00[0]") + len("sites\x00"+site)
	// The site keeps three list entries, the document's group, the index list
	// and its own group, each charged two string headers, and the index list's
	// site.
	withLists := sitesOnly + int64(tokens+len(list)) + 96
	for _, tt := range []struct {
		name  string
		lists bool
		want  int64
	}{
		{"sites only", false, sitesOnly},
		{"with lists", true, withLists},
	} {
		t.Run(tt.name, func(t *testing.T) {
			budget := newSiteBudget()
			if _, _, _, err := extractImages(doc, budget, tt.lists); err != nil {
				t.Fatalf("extractImages() error = %v", err)
			}
			if budget.used != tt.want {
				t.Errorf("budget used = %d, want %d", budget.used, tt.want)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_AliasVisitsCountOnlyInsideAliases(t *testing.T) {
	var b strings.Builder
	b.WriteString("containers:\n")
	for i := range 50 {
		fmt.Fprintf(&b, "  - {name: c%d, image: example.com/a:%d}\n", i, i)
	}
	if _, _, _, err := extractImages([]byte(b.String()), &siteBudget{limit: 1 << 20, aliasLimit: 1}, true); err != nil {
		t.Errorf("extractImages() error = %v, want none for a document without aliases", err)
	}
	budget := &siteBudget{limit: 1 << 20, aliasLimit: 1000}
	_, sites, _, err := extractImages([]byte(aliasBomb(6, "{a: b}")), budget, true)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "visits more than 1000")
	if sites != nil {
		t.Errorf("sites = %d entries, want nil with the error", len(sites))
	}
}

func TestExtractImageSitesFromYAML_IdentityThroughMergeKeys(t *testing.T) {
	doc := func(apiVersion, image string) string {
		return `<<: [{apiVersion: ` + apiVersion + `}, {kind: Deployment}]
metadata: {<<: {name: web, namespace: ns}}
spec: {template: {spec: {containers: [{name: app, image: ` + image + `}]}}}
`
	}
	core, custom := doc("apps/v1", "example.com/a:1"), doc("example.com/v1", "example.com/b:1")
	before, err := ExtractImageSitesFromYAML([]byte(core + "---\n" + custom))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	want := map[string]string{
		"apps/v1 Deployment ns/web:spec.template.spec.containers[app].image":        "example.com/a:1",
		"example.com/v1 Deployment ns/web:spec.template.spec.containers[app].image": "example.com/b:1",
	}
	if !maps.Equal(before, want) {
		t.Errorf("sites = %v, want %v", before, want)
	}
	after, err := ExtractImageSitesFromYAML([]byte(custom + "---\n" + core))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !maps.Equal(before, after) {
		t.Errorf("sites of swapped documents = %v, want %v", after, before)
	}
}

func TestExtractImageSitesFromYAML_ListItems(t *testing.T) {
	item := func(apiVersion, image string) string {
		return `  - apiVersion: ` + apiVersion + `
    kind: Deployment
    metadata: {name: web, namespace: ns}
    spec: {template: {spec: {containers: [{name: app, image: ` + image + `}]}}}
`
	}
	core := item("apps/v1", "example.com/a:1")
	custom := item("example.com/v1", "example.com/b:1")
	tests := []struct {
		name         string
		doc, swapped string
		want         map[string]string
	}{
		{
			name:    "items of one List",
			doc:     "apiVersion: v1\nkind: List\nitems:\n" + core + custom,
			swapped: "apiVersion: v1\nkind: List\nitems:\n" + custom + core,
			want: map[string]string{
				"apps/v1 Deployment ns/web:spec.template.spec.containers[app].image":        "example.com/a:1",
				"example.com/v1 Deployment ns/web:spec.template.spec.containers[app].image": "example.com/b:1",
			},
		},
		{
			name:    "two Lists without names",
			doc:     "apiVersion: v1\nkind: List\nitems:\n" + core + "---\napiVersion: v1\nkind: List\nitems:\n" + custom,
			swapped: "apiVersion: v1\nkind: List\nitems:\n" + custom + "---\napiVersion: v1\nkind: List\nitems:\n" + core,
			want: map[string]string{
				"apps/v1 Deployment ns/web:spec.template.spec.containers[app].image":        "example.com/a:1",
				"example.com/v1 Deployment ns/web:spec.template.spec.containers[app].image": "example.com/b:1",
			},
		},
		{
			name:    "objects in a list of another object",
			doc:     "apiVersion: example.com/v1\nkind: Bundle\nresources:\n" + core + custom,
			swapped: "apiVersion: example.com/v1\nkind: Bundle\nresources:\n" + custom + core,
			want: map[string]string{
				`example.com/v1 Bundle:resources[object="apps/v1 Deployment ns/web"].spec.template.spec.containers[app].image`:        "example.com/a:1",
				`example.com/v1 Bundle:resources[object="example.com/v1 Deployment ns/web"].spec.template.spec.containers[app].image`: "example.com/b:1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !maps.Equal(before, tt.want) {
				t.Errorf("sites = %v, want %v", before, tt.want)
			}
			after, err := ExtractImageSitesFromYAML([]byte(tt.swapped))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !maps.Equal(before, after) {
				t.Errorf("sites of swapped objects = %v, want %v", after, before)
			}
		})
	}
}

func TestExtractImageSitesFromYAML_ManyRepeats(t *testing.T) {
	const n = 2000
	var b strings.Builder
	b.WriteString("containers:\n")
	for i := range n {
		fmt.Fprintf(&b, "  - name: same\n    image: example.com/app:%d\n", i)
	}
	sites, err := ExtractImageSitesFromYAML([]byte(b.String()))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if len(sites) != n {
		t.Fatalf("got %d sites, want %d", len(sites), n)
	}
	if got := sites["document:containers[same]#"+strconv.Itoa(n)+".image"]; got != "example.com/app:"+strconv.Itoa(n-1) {
		t.Errorf("last site = %q, want example.com/app:%d", got, n-1)
	}
}

func TestExtractImageSitesFromYAML_ReorderedFlagsSameSites(t *testing.T) {
	render := func(args ...string) []byte {
		return []byte(`containers:
  - name: manager
    image: example.com/manager:1
    args: ["` + strings.Join(args, `", "`) + `"]
`)
	}
	before, err := ExtractImageSitesFromYAML(render("--verbose", "--a-image=example.com/a:1", "--b-image=example.com/b:1"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	after, err := ExtractImageSitesFromYAML(render("--b-image=example.com/b:1", "--a-image=example.com/a:1"))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !maps.Equal(before, after) {
		t.Errorf("sites = %v and %v, want the same", before, after)
	}
}

func TestExtractImageSitesFromYAML_InvalidYAML(t *testing.T) {
	_, err := ExtractImageSitesFromYAML([]byte(":\n  - [\n"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

func TestExtractImageSitesFromYAML_NoImageReplacesAnother(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want map[string]string
	}{
		{
			name: "list elements with the same name",
			doc: `items:
  - name: worker
    image: example.com/a:1
  - name: worker
    image: example.com/b:1
`,
			want: map[string]string{
				"document:items[worker].image":   "example.com/a:1",
				"document:items[worker]#2.image": "example.com/b:1",
			},
		},
		{
			name: "named element whose name is another element's index",
			doc: `items:
  - image: example.com/a:1
  - name: "0"
    image: example.com/b:1
`,
			want: map[string]string{
				"document:items[0].image":        "example.com/a:1",
				`document:items[name="0"].image`: "example.com/b:1",
			},
		},
		{
			name: "image mapping and image scalar under one key",
			doc: `spec:
  image:
    repository: example.com/a
    tag: "1"
  image: example.com/b:2
`,
			want: map[string]string{
				"document:spec.image":   "example.com/a:1",
				"document:spec.image#2": "example.com/b:2",
			},
		},
		{
			name: "dotted key beside the nested keys it spells",
			doc: `spec:
  a.b:
    image: example.com/a:1
  a:
    b:
      image: example.com/b:2
`,
			want: map[string]string{
				`document:spec["a.b"].image`: "example.com/a:1",
				"document:spec.a.b.image":    "example.com/b:2",
			},
		},
		{
			name: "document named like a counted repeat",
			doc: `kind: Job
metadata:
  name: j
image: example.com/a:1
---
kind: Job
metadata:
  name: j
image: example.com/b:1
---
kind: Job
metadata:
  name: j#2
image: example.com/c:1
`,
			want: map[string]string{
				`"" Job j:image`:     "example.com/a:1",
				`"" Job j#2:image`:   "example.com/b:1",
				`"" Job j#2#2:image`: "example.com/c:1",
			},
		},
		{
			name: "container reached through an alias",
			doc: `initContainers:
  - &shared
    name: shared
    image: example.com/app:1
    env:
      - name: HELPER
        value: example.com/helper:1
containers:
  - *shared
`,
			want: map[string]string{
				"document:initContainers[shared].image":       "example.com/app:1",
				"document:initContainers[shared].env[HELPER]": "example.com/helper:1",
				"document:containers[shared].image":           "example.com/app:1",
				"document:containers[shared].env[HELPER]":     "example.com/helper:1",
			},
		},
		{
			name: "args named by flag or index and env by name",
			doc: `containers:
  - name: manager
    image: example.com/manager:1
    args:
      - --verbose
      - --worker-image=example.com/worker:1
      - --helper-image
      - example.com/helper:1
      - --image.repo=example.com/repo:1
    env:
      - name: A
        value: not-an-image
      - name: B
        value: example.com/b:1
`,
			want: map[string]string{
				"document:containers[manager].image":                     "example.com/manager:1",
				"document:containers[manager].args[--worker-image]":      "example.com/worker:1",
				"document:containers[manager].args[3]":                   "example.com/helper:1",
				`document:containers[manager].args[name="--image.repo"]`: "example.com/repo:1",
				"document:containers[manager].env[B]":                    "example.com/b:1",
			},
		},
		{
			name: "repeated flags counted over the whole field",
			doc: `containers:
  - name: manager
    image: example.com/manager:1
    command:
      - --image
      - --image=example.com/a:1
      - --image=example.com/b:1
`,
			want: map[string]string{
				"document:containers[manager].image":              "example.com/manager:1",
				"document:containers[manager].command[--image]#2": "example.com/a:1",
				"document:containers[manager].command[--image]#3": "example.com/b:1",
			},
		},
		{
			name: "map key and list name that are the same text",
			doc: `spec:
  a.b:
    image: example.com/a:1
list:
  - name: a.b
    image: example.com/b:1
`,
			want: map[string]string{
				`document:spec["a.b"].image`:      "example.com/a:1",
				`document:list[name="a.b"].image`: "example.com/b:1",
			},
		},
		{
			name: "repeated env name replaced before any read is not counted",
			doc: `containers:
  - name: manager
    image: example.com/manager:1
    env:
      - name: HELPER
        value: disabled
      - name: HELPER
        value: example.com/helper:1
`,
			want: map[string]string{
				"document:containers[manager].image":       "example.com/manager:1",
				"document:containers[manager].env[HELPER]": "example.com/helper:1",
			},
		},
		{
			name: "repeated env name read before it is replaced is counted",
			doc: `containers:
  - name: manager
    image: example.com/manager:1
    env:
      - name: HELPER
        value: disabled
      - name: CAPTURE
        value: $(HELPER)
      - name: HELPER
        value: example.com/helper:1
`,
			want: map[string]string{
				"document:containers[manager].image":         "example.com/manager:1",
				"document:containers[manager].env[HELPER]#2": "example.com/helper:1",
			},
		},
		{
			name: "objects that differ only by apiVersion",
			doc: `apiVersion: a.example.com/v1
kind: Certificate
metadata:
  name: tls
image: example.com/a:1
---
apiVersion: b.example.com/v1
kind: Certificate
metadata:
  name: tls
image: example.com/b:1
`,
			want: map[string]string{
				"a.example.com/v1 Certificate tls:image": "example.com/a:1",
				"b.example.com/v1 Certificate tls:image": "example.com/b:1",
			},
		},
		{
			name: "explicit nulls in names",
			doc: `kind: Deployment
metadata:
  name: web
  namespace: null
spec:
  containers:
    - name: ~
      image: example.com/app:1
`,
			want: map[string]string{`"" Deployment web:spec.containers[0].image`: "example.com/app:1"},
		},
		{
			name: "same image at two sites",
			doc: `containers:
  - name: a
    image: example.com/same:1
  - name: b
    image: example.com/same:1
`,
			want: map[string]string{
				"document:containers[a].image": "example.com/same:1",
				"document:containers[b].image": "example.com/same:1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ExtractImageSitesFromYAML() = %v, want %v", got, tt.want)
			}
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if images := slices.Compact(slices.Sorted(maps.Values(got))); !slices.Equal(images, set.Images) {
				t.Errorf("site images = %v, want the set's images %v", images, set.Images)
			}
		})
	}
}

func TestExtractContainerImagesFromYAML(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string           // substring of the error, when set
	}{
		{name: "containers and init containers of a workload", data: `kind: Deployment
spec:
  template:
    spec:
      initContainers: [{name: init, image: example.com/op/init:1.0.0}]
      containers:
      - {name: op, image: example.com/op/operator:1.0.0}
      - {name: sidecar, image: example.com/op/operator:1.0.0}
`, want: []string{"example.com/op/init:1.0.0", "example.com/op/operator:1.0.0"}},
		{name: "pod spec nested in a CronJob", data: `kind: CronJob
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers: [{name: job, image: example.com/op/job:1.0.0}]
`, want: []string{"example.com/op/job:1.0.0"}},
		{name: "image outside a container", data: `kind: ConfigMap
data:
  image: example.com/op/operator:0.9.0
---
kind: Deployment
spec:
  template:
    spec:
      containers:
      - name: op
        image: example.com/op/operator:1.0.0
        env: [{name: INIT_IMAGE, value: example.com/op/init:1.0.0}]
        args: [--helper-image=example.com/op/helper:1.0.0]
`, want: []string{"example.com/op/operator:1.0.0"}},
		{name: "container list in a CRD schema default", data: `kind: CustomResourceDefinition
spec:
  versions:
  - name: v1
    schema:
      openAPIV3Schema:
        properties:
          spec:
            default:
              template:
                spec:
                  containers: [{name: op, image: example.com/op/operator:1.0.0}]
---
kind: Deployment
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/new/operator:2.0.0}]
`, want: []string{"example.com/new/operator:2.0.0"}},
		{name: "container list in a custom resource", data: `apiVersion: example.com/v1
kind: Example
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/operator:1.0.0}]
---
kind: Pod
spec:
  containers: [{name: op, image: example.com/new/operator:2.0.0}]
`, want: []string{"example.com/new/operator:2.0.0"}},
		{name: "workloads by API group, and custom resources named like them", data: `apiVersion: v1
kind: Pod
spec:
  containers: [{name: op, image: example.com/op/pod:1.0.0}]
---
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/job:1.0.0}]
---
apiVersion: example.com/v1
kind: Deployment
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/custom:1.0.0}]
---
apiVersion: example.com/v1
kind: DeploymentList
items:
- spec:
    template:
      spec:
        containers: [{name: op, image: example.com/op/custom-item:1.0.0}]
---
apiVersion: v1
kind: List
items:
- apiVersion: apps/v1
  kind: DaemonSet
  spec:
    template:
      spec:
        containers: [{name: op, image: example.com/op/daemon:1.0.0}]
- apiVersion: apps/v1
  kind: Job
  spec:
    template:
      spec:
        containers: [{name: op, image: example.com/op/wrong-group:1.0.0}]
`, want: []string{"example.com/op/daemon:1.0.0", "example.com/op/job:1.0.0", "example.com/op/pod:1.0.0"}},
		{name: "workload in the items of a custom resource, which Helm creates as its own object", data: `apiVersion: example.com/v1
kind: Fleet
items:
- apiVersion: apps/v1
  kind: Deployment
  metadata: {name: op}
  spec:
    template:
      spec:
        containers: [{name: op, image: example.com/op/operator:1.0.0}]
`, want: []string{"example.com/op/operator:1.0.0"}},
		{name: "StatefulSet, ReplicaSet and ReplicationController", data: `apiVersion: apps/v1
kind: StatefulSet
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/stateful:1.0.0}]
---
apiVersion: apps/v1
kind: ReplicaSet
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/replica:1.0.0}]
---
apiVersion: v1
kind: ReplicationController
spec:
  template:
    spec:
      containers: [{name: op, image: example.com/op/controller:1.0.0}]
`, want: []string{"example.com/op/controller:1.0.0", "example.com/op/replica:1.0.0", "example.com/op/stateful:1.0.0"}},
		{name: "container image a number", data: `kind: Pod
spec:
  containers: [{name: op, image: 1.5}]
`, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "decode the pod spec of a Pod"},
		{name: "pod spec that is not a mapping", data: `kind: Deployment
spec:
  template: [a]
`, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "decode the pod spec of a Deployment"},
		{name: "container name or image null or absent", data: `kind: Pod
spec:
  containers:
  - {name: null, image: example.com/op/unnamed:1.0.0}
  - {image: example.com/op/nameless:1.0.0}
  - {name: sidecar, image: example.com/op/sidecar:1.0.0}
`, want: []string{"example.com/op/sidecar:1.0.0"}},
		{name: "named container with a null image", data: "kind: Pod\nspec:\n  containers: [{name: op, image: null}]\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "the Pod container op has no image"},
		{name: "named container with no image", data: "kind: Pod\nspec:\n  containers: [{name: helper}]\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "the Pod container helper has no image"},
		{name: "init container with an empty image", data: `kind: Deployment
spec:
  template:
    spec:
      initContainers: [{name: init, image: ""}]
      containers: [{name: op, image: example.com/op/operator:1.0.0}]
`, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "the Deployment container init has no image"},
		{name: "container whose image is only blanks", data: "kind: Pod\nspec:\n  containers: [{name: op, image: \"  \"}]\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "the Pod container op has no image"},
		{name: "document the reader refuses", data: "apiVersion: v1\nspec: {}\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "a rendered manifest document names no kind"},
		{name: "List item whose apiVersion does not parse, an error for a workload only", data: `apiVersion: v1
kind: List
items:
- {apiVersion: a/b/c, kind: ConfigMap, data: {image: example.com/op/ignored:1.0.0}}
- apiVersion: a/b/c
  kind: Pod
  spec: {containers: [{name: op, image: example.com/op/operator:1.0.0}]}
`, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse the apiVersion of a Pod"},
		{name: "image with no tag or registry, and a padded one", data: `kind: Deployment
spec:
  template:
    spec:
      containers:
      - {name: op, image: docker.io/acme/operator:1.0.0}
      - {name: shadow, image: acme/operator}
      - {name: helper, image: " example.com/op/helper:1.0.0 "}
`, want: []string{"acme/operator", "docker.io/acme/operator:1.0.0", "example.com/op/helper:1.0.0"}},
		{name: "no workload", data: "kind: ConfigMap\ndata: {a: b}\n"},
		{name: "workload with no pod spec", data: "kind: Deployment\nmetadata: {name: op}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExtractContainerImagesFromYAML([]byte(tt.data))
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ExtractContainerImagesFromYAML() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("ExtractContainerImagesFromYAML() = %v, want %v", got, tt.want)
			}
		})
	}
}
