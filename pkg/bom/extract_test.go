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
	"cmp"
	"context"
	"encoding/base64"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/yamlalias/yamlaliastest"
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
			name: "container images with no tag, digest or registry host",
			in: `apiVersion: v1
kind: Pod
spec:
  initContainers:
    - image: busybox
  containers:
    - image: nvidia/app
---
apiVersion: trainer.kubeflow.org/v1alpha1
kind: ClusterTrainingRuntime
spec:
  containers:
    - image: pytorch/pytorch
    - <<: {image: nvidia/merged}
---
apiVersion: v1
kind: Pod
spec:
  containers:
    - image: "nvidia/{{ .Values.name }}"
    - image: /app
    - image: "true"
`,
			want: []string{"busybox", "nvidia/app", "nvidia/merged", "pytorch/pytorch"},
		},
		{
			name: "placeholders outside a container list",
			in: `apiVersion: nvidia.com/v1
kind: ClusterPolicy
spec:
  driver:
    enabled: false
    image: driver
  vgpuManager:
    enabled: false
    image: vgpu-manager
  operator:
    initContainer:
      image: cuda
  merged:
    <<: {image: dcgm}
`,
			want: []string{},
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
			name: "CRD triplet treats a null version as absent",
			in:   "spec:\n  dcgm: {repository: nvcr.io/nvidia, image: dcgm, version: null}\n",
			want: []string{"nvcr.io/nvidia/dcgm"},
		},
		{
			name: "CRD triplet trims the newline of a block scalar",
			in: `spec:
  repository: nvcr.io/nvidia
  image: dcgm
  version: |
    v1
`,
			want: []string{"nvcr.io/nvidia/dcgm:v1"},
		},
		{
			name: "CRD triplet treats a null repository as absent",
			in:   "spec:\n  dcgm: {repository: null, image: dcgm, version: v1}\n",
			want: []string{"dcgm:v1"},
		},
		{
			name: "CRD triplet treats a null image as absent",
			in:   "spec:\n  dcgm: {repository: nvcr.io/nvidia, image: null, version: v1}\n",
			want: []string{},
		},
		{
			name: "Skyhook Package treats a null containerSHA as absent",
			in: `spec:
  tag: {image: ghcr.io/nvidia/tuned, version: 0.1.2, containerSHA: null}
  digest: {image: ghcr.io/nvidia/setup, version: "sha256:` + strings.Repeat("ab", 32) + `", containerSHA: null}
`,
			want: []string{
				"ghcr.io/nvidia/setup@sha256:" + strings.Repeat("ab", 32),
				"ghcr.io/nvidia/tuned:0.1.2",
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
		// shared reports an alias or a merge key, which site extraction
		// refuses.
		shared bool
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
			name: "nameless env value followed by a nameless literal",
			container: `env:
  - value: ` + reloader + `
  - value: plain`,
			want: []string{reloader},
		},
		{
			name: "empty and null env names",
			container: `env:
  - name: ""
    value: ` + reloader + `
  - name:
    value: plain`,
			want: []string{reloader},
		},
		{
			name: "nameless env value followed by a named literal",
			container: `env:
  - value: ` + reloader + `
  - name: OTHER
    value: plain`,
			want: []string{reloader},
		},
		{
			name: "named env value followed by a nameless literal",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - value: plain`,
			want: []string{reloader},
		},
		{
			name: "repeated env name referenced by a nameless entry",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/first:v1
  - value: $(RELOADER_IMAGE)
  - name: RELOADER_IMAGE
    value: ` + reloader,
			want: []string{"quay.io/team/first:v1", reloader},
		},
		{
			name: "repeated env name after an empty reference",
			container: `env:
  - name: RELOADER_IMAGE
    value: quay.io/team/stale:v1
  - name: RELOADER_ARG
    value: $()
  - name: RELOADER_IMAGE
    value: ` + reloader,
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
			name:   "env alias",
			shared: true,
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
			name:      "base64 arg",
			container: "args: [!!binary " + base64.StdEncoding.EncodeToString([]byte(reloader)) + "]",
			want:      []string{reloader},
		},
		{
			name:      "after an aliased arg",
			shared:    true,
			container: "args: [&a plain, *a, " + reloader + "]",
			want:      []string{reloader},
		},
		{
			name:      "args and env that are mappings",
			container: "args: {a: b}\nenv: {a: {name: A, value: " + reloader + "}}",
		},
		{
			name:      "after an arg whose explicit tag does not match its value",
			container: "args: [!!int notanint, " + reloader + "]",
		},
		{
			name: "repeated env name replaced by a value that is not a scalar",
			container: `env:
  - name: RELOADER_IMAGE
    value: ` + reloader + `
  - name: RELOADER_IMAGE
    value: [plain]`,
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
			name:   "aliased args key",
			shared: true,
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
			name:   "explicit args override merged args",
			shared: true,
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
			name:   "image and args through a sequence merge key",
			shared: true,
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
			name:   "merge target merged more than once",
			shared: true,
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
			name:   "earlier merge target wins",
			shared: true,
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
			name:   "explicit args before the merge key win",
			shared: true,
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
			want: []string{"quay.io/team/operator:v1", "quay.io/team/override:v1"},
		},
		{
			name:   "explicit empty image overrides a merged image",
			shared: true,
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
			name:   "image through a merge key",
			shared: true,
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
			sites, err := ExtractImageSitesFromYAML([]byte(in))
			if tt.shared {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "an alias, a merge key or a non-scalar key")
				return
			}
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			var images []string
			for _, s := range sites {
				images = append(images, s.Images...)
			}
			if images = slices.Compact(slices.Sorted(slices.Values(images))); !slices.Equal(images, want) {
				t.Errorf("site images = %v, want %v", images, want)
			}
		})
	}
}

// TestExtractImagesFromYAML_MergedImageMapping checks that an image mapping is
// read after its merge keys apply, and that one without a merge key is read as
// written. x and y are the mappings merged into it.
func TestExtractImagesFromYAML_MergedImageMapping(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tests := []struct {
		name    string
		x, y    string
		image   string
		want    string // empty when no image is found
		wantErr string // position text of the refusal, empty when the input is valid
	}{
		{name: "all parts merged", x: "{repository: example.com/app, tag: v1}", image: "{<<: *x}",
			want: "example.com/app:v1"},
		{name: "all parts merged through a list", x: "{repository: example.com/app, tag: v1}", image: "{<<: [*x]}",
			want: "example.com/app:v1"},
		{name: "repository merged", x: "{repository: example.com/app}", image: "{<<: *x, tag: v1}",
			want: "example.com/app:v1"},
		{name: "tag merged", x: "{tag: v1}", image: "{repository: example.com/app, <<: *x}",
			want: "example.com/app:v1"},
		{name: "digest merged", x: `{digest: "` + digest + `"}`, image: "{repository: example.com/app, tag: v1, <<: *x}",
			want: "example.com/app:v1@" + digest},
		{name: "name merged", x: "{name: app}", image: "{<<: *x, repository: example.com/team, tag: v1}",
			want: "example.com/team/app:v1"},
		{name: "merged mapping written inline", image: "{<<: {repository: example.com/app, tag: v1}}",
			want: "example.com/app:v1"},
		{name: "parts from two merged mappings", x: "{repository: example.com/app}", y: "{tag: v1}", image: "{<<: [*x, *y]}",
			want: "example.com/app:v1"},
		{name: "earlier merged mapping wins", x: "{repository: example.com/app}",
			y: "{repository: example.com/old, tag: v1}", image: "{<<: [*x, *y]}", want: "example.com/app:v1"},
		{name: "nested merge", x: "{repository: example.com/app, tag: v0}", y: "{<<: *x, tag: v1}", image: "{<<: *y}",
			want: "example.com/app:v1"},
		{name: "direct keys before the merge key win", x: "{name: old, repository: example.com/old, tag: v0}",
			image: "{name: app, repository: example.com/team, tag: v1, <<: *x}", want: "example.com/team/app:v1"},
		{name: "direct keys after the merge key win", x: "{name: old, repository: example.com/old, tag: v0}",
			image: "{<<: *x, name: app, repository: example.com/team, tag: v1}", want: "example.com/team/app:v1"},
		{name: "direct digest wins", x: "{digest: sha256:abc}",
			image: `{<<: *x, repository: example.com/app, digest: "` + digest + `"}`, want: "example.com/app@" + digest},
		{name: "direct null tag wins", x: "{repository: example.com/app, tag: v1}", image: "{<<: *x, tag: null}",
			want: "example.com/app"},
		{name: "direct repository wins over a merged null", x: "{repository: null, tag: v1}",
			image: "{<<: *x, repository: example.com/app}", want: "example.com/app:v1"},
		{name: "merged empty tag and digest are not set", x: `{tag: "", digest: null}`,
			image: "{<<: *x, repository: example.com/app}", want: "example.com/app"},
		{name: "quoted merge key is a string key", x: "{repository: example.com/app, tag: v1}", image: `{"<<": *x}`},
		{name: "earlier of two merge keys wins", x: "{repository: example.com/app}", y: "{repository: example.com/old, tag: v1}",
			image: "{<<: *x, <<: *y}", want: "example.com/app:v1"},
		{name: "direct empty tag wins", x: "{repository: example.com/app, tag: v1}", image: `{<<: *x, tag: ""}`,
			want: "example.com/app"},
		{name: "direct empty digest wins", x: `{repository: example.com/app, tag: v1, digest: "` + digest + `"}`,
			image: `{<<: *x, digest: ""}`, want: "example.com/app:v1"},
		{name: "direct empty repository wins", x: "{repository: example.com/app, tag: v1}",
			image: `{<<: *x, repository: ""}`, wantErr: `field "repository" at line 4, column`},
		{name: "direct tag that is a mapping wins", x: "{repository: example.com/app, tag: v1}",
			image: "{<<: *x, tag: {}}", wantErr: `field "tag" at line 4, column`},
		{name: "direct tag set again to an empty one", x: "{repository: example.com/app, tag: v0}",
			image: `{<<: *x, tag: v1, tag: ""}`, want: "example.com/app:v1"},
		{name: "alias key is not read by its anchor name, tag for repository", x: "{key: &tag repository}",
			y: "{repository: example.com/default}", image: "{<<: *y, *tag : example.com/app}", want: "example.com/app"},
		{name: "alias key is not read by its anchor name, digest for tag", x: "{key: &digest tag}",
			y: "{repository: example.com/app}", image: "{<<: *y, *digest : v1}", want: "example.com/app:v1"},
		{name: "alias key is not read by its anchor name, tag for another member", x: "{key: &tag pullPolicy}",
			y: "{repository: example.com/app}", image: "{<<: *y, *tag : Always}", want: "example.com/app"},
		{name: "no merge key, key written as an alias is not read", x: "repository",
			image: "{*x : example.com/app, tag: v1}"},
		{name: "no merge key, tag set again to an empty one", image: `{repository: example.com/app, tag: v1, tag: ""}`,
			want: "example.com/app:v1"},
		{name: "no merge key, tag set again to null", image: "{repository: example.com/app, tag: v1, tag: null}",
			want: "example.com/app:v1"},
		{name: "no merge key, digest set again to an empty one",
			image: `{repository: example.com/app, digest: "` + digest + `", digest: ""}`, want: "example.com/app@" + digest},
		{name: "no merge key, null repository set again", image: "{repository: null, repository: example.com/app}",
			wantErr: `field "repository" at line 4, column`},
		{name: "no merge key, tag that is a list set again", image: "{repository: example.com/app, tag: [v0], tag: v1}",
			wantErr: `field "tag" at line 4, column`},
		{name: "registry merged", x: "{registry: example.com}", image: "{repository: team/app, tag: v1, <<: *x}",
			wantErr: `field "registry" at line 1, column 8 is not combined`},
		{name: "empty registry merged", x: `{registry: ""}`, image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "registry" at line 1, column 8 is not combined`},
		{name: "null registry merged", x: "{registry: null}", image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "registry" at line 1, column 8 is not combined`},
		{name: "empty name merged", x: `{name: ""}`, image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "name" at line 1, column 14 must be a non-null, non-empty scalar`},
		{name: "null name merged", x: "{name: null}", image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "name" at line 1, column 14 must be a non-null, non-empty scalar`},
		{name: "empty list as tag merged into a mapping with no name", x: "{tag: []}", image: "{<<: *x}",
			wantErr: `field "tag" at line 1, column 13 must be a non-null, non-empty scalar`},
		{name: "null repository merged", x: "{repository: null, tag: v1}", image: "{<<: *x}",
			wantErr: `field "repository" at line 1, column 20 must be a non-null, non-empty scalar`},
		{name: "tag that is a list merged", x: "{tag: [v1]}", image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "tag" at line 1, column 13 must be a non-null, non-empty scalar`},
		{name: "truncated digest merged", x: "{digest: sha256:abc}", image: "{<<: *x, repository: example.com/app}",
			wantErr: `field "digest" at line 1, column 16 must be a digest`},
	}
	for _, tt := range tests {
		for _, key := range []string{imageKey, "scalingPodImage"} {
			t.Run(tt.name+"/"+key, func(t *testing.T) {
				in := "x: &x " + tt.x + "\ny: &y " + tt.y + "\nspec:\n  " + key + ": " + tt.image + "\n"
				want := []string{}
				if tt.want != "" {
					want = append(want, tt.want)
				}
				images, err := ExtractImagesFromYAML([]byte(in))
				set, setErr := ExtractImageSetFromYAML([]byte(in))
				if tt.wantErr != "" {
					errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
					errorstest.WantError(t, setErr, errors.ErrCodeInvalidRequest, tt.wantErr)
					if !IsInvalidStructuredImageDescriptor(err) {
						t.Errorf("IsInvalidStructuredImageDescriptor(%v) = false, want true", err)
					}
					return
				}
				if err != nil || setErr != nil {
					t.Fatalf("ExtractImagesFromYAML() error = %v, ExtractImageSetFromYAML() error = %v", err, setErr)
				}
				if !slices.Equal(images, want) || !slices.Equal(set.Images, want) {
					t.Errorf("ExtractImagesFromYAML() = %v, ExtractImageSetFromYAML() images = %v, want %v",
						images, set.Images, want)
				}
			})
		}
	}
}

func TestExtractImagesFromYAML_MergedRegistryInEmbeddedYAML(t *testing.T) {
	in := "data:\n  values.yaml: |\n    x: &x {registry: example.com}\n    image: {<<: *x, repository: team/app, tag: v1}\n"
	_, err := ExtractImagesFromYAML([]byte(in))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "YAML document embedded in the scalar at line 2")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `field "registry" at line 1, column 8 is not combined`)
}

func TestContainerValueImagesScansEachMappingOnce(t *testing.T) {
	var doc yaml.Node
	in := "image: quay.io/team/operator:v1\nargs:\n  - --worker-image=quay.io/team/worker:v1\n"
	if err := yaml.Unmarshal([]byte(in), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	x := &extraction{containers: map[*yaml.Node]*containerFields{}, scanned: map[*yaml.Node]bool{}}
	want := []passedImage{{image: "quay.io/team/worker:v1", leaf: "args[--worker-image]"}}
	if got := containerValueImages(n, x); !reflect.DeepEqual(got, want) {
		t.Fatalf("first containerValueImages() = %v, want %v", got, want)
	}
	if got := containerValueImages(n, x); got != nil {
		t.Errorf("second containerValueImages() = %v, want nil", got)
	}
}

func TestContainerFieldsOfEndsMergeCycle(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("&self\n<<: *self\nimage: quay.io/team/operator:v1\n"), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	n := doc.Content[0]
	got := containerFieldsOf(n, map[*yaml.Node]*containerFields{})
	if want := (containerFields{image: n.Content[3]}); got != want {
		t.Errorf("containerFieldsOf() = %+v, want %+v", got, want)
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
			if got := containerFieldsOf(n, memo); got != tt.want {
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

func TestExtractImageSetFromYAML_AliasCycle(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr string // position text of the refusal, empty when the input is valid
	}{
		{name: "sequence holds an alias to itself", in: "a: &a [*a]\n", wantErr: "alias *a at line 1, column 8"},
		{name: "merge key names its own mapping",
			in: "&self\n<<: *self\nimage: quay.io/team/operator:v1\n", wantErr: "alias *self at line 2, column 5"},
		{name: "cycle under a mapping whose args are read",
			in:      "image: quay.io/team/operator:v1\nargs: &args [*args]\n",
			wantErr: "alias *args at line 2, column 14"},
		{name: "env entry merges itself",
			in:      "image: quay.io/team/operator:v1\nenv: [&e {name: A, value: quay.io/team/worker:v1, <<: *e}]\n",
			wantErr: "alias *e at line 2, column 55"},
		{name: "image mapping merges itself",
			in:      "image: &i {repository: example.com/app, tag: v1, <<: *i}\n",
			wantErr: "alias *i at line 1, column 54"},
		{name: "image mapping merges one that merges it",
			in:      "image: &i {<<: &j {<<: *i, tag: v1}, repository: example.com/app}\n",
			wantErr: "alias *i at line 1, column 24"},
		{name: "cycle inside embedded YAML",
			in:      "kind: ConfigMap\ndata:\n  config.yaml: |\n    image: quay.io/team/operator:v1\n    a: &a [*a]\n",
			wantErr: "embedded in the scalar at line 3: [INVALID_REQUEST] cyclic YAML alias: the alias *a at line 2, column 8"},
		{name: "cycle two embedded documents deep",
			in: "kind: ConfigMap\ndata:\n  outer.yaml: |\n    inner.yaml: |\n      a: &a [*a]\n      b: 1\n",
			wantErr: "embedded in the scalar at line 3: [INVALID_REQUEST] YAML document embedded in the scalar at line 1: " +
				"[INVALID_REQUEST] cyclic YAML alias: the alias *a at line 1, column 8"},
		{name: "cycle in a document after one that uses an alias",
			in:      "a: &x\n  image: quay.io/team/operator:v1\nb: *x\n---\na: &a [*a]\n",
			wantErr: "alias *a at line 5, column 8"},
		{name: "one anchor used in several places",
			in: `shared: &shared
  image: quay.io/team/sidecar:v1
pod: &pod
  containers: [*shared, *shared]
copies: [*pod, *pod]
`,
			want: []string{"quay.io/team/sidecar:v1"}},
		{name: "merge key chain that is not a cycle",
			in: `base: &base
  image: quay.io/team/base:v1
mid: &mid
  <<: *base
  name: mid
spec:
  containers:
    - <<: [*mid, *base]
      name: app
`,
			want: []string{"quay.io/team/base:v1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set, err := ExtractImageSetFromYAML([]byte(tt.in))
			images, imagesErr := ExtractImagesFromYAML([]byte(tt.in))
			if tt.wantErr != "" {
				substr := tt.wantErr + " refers to a node that contains it"
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, substr)
				errorstest.WantError(t, imagesErr, errors.ErrCodeInvalidRequest, substr)
				return
			}
			if err != nil || imagesErr != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v, ExtractImagesFromYAML() error = %v", err, imagesErr)
			}
			if !reflect.DeepEqual(set.Images, tt.want) {
				t.Errorf("ExtractImageSetFromYAML() images = %v, want %v", set.Images, tt.want)
			}
			if !reflect.DeepEqual(images, tt.want) {
				t.Errorf("ExtractImagesFromYAML() = %v, want %v", images, tt.want)
			}
		})
	}
}

// aliasFanOut returns a mapping whose anchor at each of levels nesting levels
// is a sequence of two aliases to the anchor below it, so the walk reaches
// 10*(2^levels-1) - 6*levels nodes through aliases.
func aliasFanOut(levels int, indent string) string {
	doc := yamlaliastest.FanOut{Width: 2, Levels: levels, Leaf: "{image: example.com/a:1}"}.String()
	return strings.TrimSuffix(indent+strings.ReplaceAll(doc, "\n", "\n"+indent), indent)
}

// mergeFanOut returns an image mapping that gets its parts through levels
// nesting levels, each of which merges the one below it twice.
func mergeFanOut(levels int) string {
	parts := "{repository: example.com/a, tag: \"1\"}"
	for i := range levels {
		parts = fmt.Sprintf("{<<: [&m%d %s, *m%d]}", i, parts, i)
	}
	return "image: " + parts + "\n"
}

// aliasList returns a mapping with an image and a sequence of n aliases to one
// scalar, so the walk reaches exactly n nodes through aliases.
func aliasList(n int, indent string) string {
	return indent + "image: example.com/a:1\n" + indent + "s: &s v\n" +
		indent + "l: [" + strings.Repeat("*s, ", n-1) + "*s]\n"
}

func TestExtractImageSetFromYAML_AliasNodeLimit(t *testing.T) {
	limit := defaults.ImageWalkAliasNodeLimit
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr string // text after the error code, empty when the input is read
		wantAt  string // text after the limit in the error, when the row checks it
	}{
		{name: "fan-out far over the limit", in: aliasFanOut(40, ""),
			wantErr: "runaway YAML aliases: following YAML aliases reaches more than"},
		{name: "fan-out under the limit", in: aliasFanOut(10, ""), want: []string{"example.com/a:1"}},
		{name: "merge fan-out far over the limit", in: mergeFanOut(40),
			wantErr: "runaway YAML aliases: following YAML aliases reaches more than"},
		{name: "merge fan-out under the limit", in: mergeFanOut(10), want: []string{"example.com/a:1"}},
		{name: "aliases reaching the limit", in: aliasList(limit, ""), want: []string{"example.com/a:1"}},
		{name: "aliases reaching one node past the limit", in: aliasList(limit+1, ""),
			wantErr: "runaway YAML aliases: following YAML aliases reaches more than",
			wantAt:  ", passing the limit at line 2, column 4"},
		{name: "fan-out inside embedded YAML",
			in: "kind: ConfigMap\ndata:\n  config.yaml: |\n" + aliasFanOut(40, "    "),
			wantErr: "YAML document embedded in the scalar at line 3: [INVALID_REQUEST] runaway YAML aliases: " +
				"following YAML aliases reaches more than"},
		{name: "embedded documents share one limit",
			in: "kind: ConfigMap\ndata:\n  one.yaml: |\n" + aliasList(limit/2+1, "    ") +
				"  two.yaml: |\n" + aliasList(limit/2+1, "    "),
			wantErr: "YAML document embedded in the scalar at line 7: [INVALID_REQUEST] runaway YAML aliases: " +
				"following YAML aliases reaches more than",
			wantAt: ", passing the limit at line 2, column 4"},
		{name: "embedded YAML reached again through aliases is walked once",
			in:   "doc: &d |\n" + aliasList(limit*2/3, "  ") + "refs: [*d, *d]\n",
			want: []string{"example.com/a:1"}},
		{name: "embedded YAML first reached through an alias",
			in:   "? &k |\n  image: example.com/a:1\n  name: app\n: v\nrefs: [*k]\n",
			want: []string{"example.com/a:1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set, err := ExtractImageSetFromYAML([]byte(tt.in))
			images, imagesErr := ExtractImagesFromYAML([]byte(tt.in))
			if tt.wantErr != "" {
				substr := fmt.Sprintf("%s %d nodes%s", tt.wantErr, limit, tt.wantAt)
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, substr)
				errorstest.WantError(t, imagesErr, errors.ErrCodeInvalidRequest, substr)
				return
			}
			if err != nil || imagesErr != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v, ExtractImagesFromYAML() error = %v", err, imagesErr)
			}
			if !reflect.DeepEqual(set.Images, tt.want) {
				t.Errorf("ExtractImageSetFromYAML() images = %v, want %v", set.Images, tt.want)
			}
			if !reflect.DeepEqual(images, tt.want) {
				t.Errorf("ExtractImagesFromYAML() = %v, want %v", images, tt.want)
			}
		})
	}
}

func TestExtractImageSetFromYAML_WithAliasLimitWarning(t *testing.T) {
	limit := defaults.ImageWalkAliasNodeLimit
	// The walk passes the limit before it reaches the key after.
	const after = "after: {image: example.com/b:1}\n"
	tests := []struct {
		name      string
		in        string
		want      []string
		wantWarns int
		wantCycle bool
	}{
		{name: "under the limit", in: aliasList(limit, ""), want: []string{"example.com/a:1"}},
		{name: "past the limit", in: aliasFanOut(16, "") + after,
			want: []string{"example.com/a:1", "example.com/b:1"}, wantWarns: 1},
		{name: "past the limit inside embedded YAML",
			in:   "kind: ConfigMap\ndata:\n  config.yaml: |\n" + aliasFanOut(16, "    ") + "    " + after,
			want: []string{"example.com/a:1", "example.com/b:1"}, wantWarns: 1},
		{name: "a cycle past the limit", in: aliasFanOut(16, "") + "loop: &l [*l]\n",
			wantWarns: 1, wantCycle: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var warns []error
			set, err := ExtractImageSetFromYAML([]byte(tt.in), WithAliasLimitWarning(t.Context(), func(err error) {
				warns = append(warns, err)
			}))
			if len(warns) != tt.wantWarns {
				t.Fatalf("warned %d times (%v), want %d", len(warns), warns, tt.wantWarns)
			}
			for _, w := range warns {
				errorstest.WantError(t, w, errors.ErrCodeInvalidRequest,
					fmt.Sprintf("following YAML aliases reaches more than %d nodes", limit))
			}
			if tt.wantCycle {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "refers to a node that contains it")
				return
			}
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if !reflect.DeepEqual(set.Images, tt.want) {
				t.Errorf("ExtractImageSetFromYAML() images = %v, want %v", set.Images, tt.want)
			}
		})
	}
}

// endsAfter is a context whose Err reports context.Canceled once armed and
// asked n more times.
type endsAfter struct {
	context.Context
	armed bool
	n     int
}

func (c *endsAfter) Err() error {
	if !c.armed {
		return nil
	}
	if c.n == 0 {
		return context.Canceled
	}
	c.n--
	return nil
}

// The full read of 40 levels would take hours, so these return only if the
// walk stops when its context ends.
func TestExtractImageSetFromYAML_WithAliasLimitWarningStopsWithContext(t *testing.T) {
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	tests := []struct {
		name      string
		in        string
		ctx       context.Context
		wantWarns int
		wantCode  errors.ErrorCode
		wantCause error
	}{
		{name: "canceled during the full read", in: aliasFanOut(40, ""),
			wantWarns: 1, wantCode: errors.ErrCodeCanceled, wantCause: context.Canceled},
		{name: "canceled during the full read of embedded YAML",
			in:        "kind: ConfigMap\ndata:\n  config.yaml: |\n" + aliasFanOut(40, "    "),
			wantWarns: 1, wantCode: errors.ErrCodeCanceled, wantCause: context.Canceled},
		{name: "past its deadline", in: aliasFanOut(40, ""), ctx: expired,
			wantCode: errors.ErrCodeTimeout, wantCause: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The walk passes the document's first nodes before it ends.
			ends := &endsAfter{Context: t.Context(), n: 50}
			ctx := cmp.Or[context.Context](tt.ctx, ends)
			warns := 0
			_, err := ExtractImageSetFromYAML([]byte(tt.in), WithAliasLimitWarning(ctx, func(error) {
				warns++
				ends.armed = true
			}))
			if warns != tt.wantWarns {
				t.Errorf("warned %d times, want %d", warns, tt.wantWarns)
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if !stderrors.Is(err, tt.wantCause) {
				t.Errorf("error %v does not wrap %v", err, tt.wantCause)
			}
		})
	}
}

// TestExtractImagesFromYAML_InvalidCRDDigest exercises the fail-loud
// guard for digests held in CRD sibling fields. A `containerSHA`, or a
// `version` that starts with `sha256:`, that digestform.IsAccepted refuses
// must surface as an invalidStructuredImageDescriptorError, which an
// embedded-YAML scalar passes up.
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
			// walkEmbeddedYAMLScalar drops a plain error, so one here would
			// vanish without even a warning.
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
			wantSub: `YAML document embedded in the scalar at line 4: [INVALID_REQUEST] ` +
				`invalid image descriptor member: field "version" at line 5, column 14`,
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

func TestExtractImageSitesFromYAML(t *testing.T) {
	const doc = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: ns
spec:
  template:
    spec:
      containers:
        - name: app
          image: example.com/app:1
          command: ["/bin/op", "example.com/cmd:1"]
          args: ["--image=example.com/flag:1", "example.com/pos:1", "--verbose"]
          env:
            - name: HELPER
              value: example.com/helper:1
            - name: CAPTURE
              value: $(HELPER)
            - name: HELPER
              value: example.com/helper:2
---
apiVersion: example.com/v1
kind: Custom
metadata:
  name: c
spec:
  scalingPodImage:
    repository: example.com/struct
    tag: "2"
---
kind: ConfigMap
metadata:
  name: cm
data:
  values.yaml: |
    image: example.com/embedded:3
    other: x
`
	const web = "apps/v1 Deployment ns/web:spec.template.spec."
	want := map[string]ImageSite{
		web + "containers[app].image": {Images: []string{"example.com/app:1"}},
		web + "containers[app].command[1]": {Images: []string{"example.com/cmd:1"},
			Lists: []string{web + "containers[app].command"}},
		web + "containers[app].args[--image]": {Images: []string{"example.com/flag:1"}},
		web + "containers[app].args[1]": {Images: []string{"example.com/pos:1"},
			Lists: []string{web + "containers[app].args"}},
		web + "containers[app].env[HELPER]":               {Images: []string{"example.com/helper:1", "example.com/helper:2"}},
		"example.com/v1 Custom c:spec.scalingPodImage":    {Images: []string{"example.com/struct:2"}},
		`ConfigMap cm:data["values.yaml"]|document:image`: {Images: []string{"example.com/embedded:3"}},
	}
	sites, err := ExtractImageSitesFromYAML([]byte(doc))
	if err != nil {
		t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
	}
	if !reflect.DeepEqual(sites, want) {
		t.Errorf("ExtractImageSitesFromYAML() = %v, want %v", sites, want)
	}
}

// TestExtractImageSitesFromYAML_SharedNodes checks that a document with an image
// key and an alias, a merge key or a mapping key that is not a scalar is
// refused, that others keep their sites, and that the image set reads both.
func TestExtractImageSitesFromYAML_SharedNodes(t *testing.T) {
	const a, w = "example.com/a:1", "example.com/w:1"
	const refused = ": image sites are not read from a document with an image key and " +
		"an alias, a merge key or a non-scalar key"
	wantSites := map[string]ImageSite{"document:image": {Images: []string{a}}}
	tests := []struct {
		name string
		doc  string
		// err is the start of the error message, or empty for none.
		err string
		set []string
	}{
		{"two mapping keys that are not scalars",
			"? [a]\n: {image: example.com/a:1}\n? {x: y}\n: {image: example.com/w:1}\n", "line 1" + refused, []string{a, w}},
		{"inline merge key", "c:\n  <<: {image: example.com/a:1}\n", "line 2" + refused, []string{a}},
		{"first of the aliases of two documents",
			"a: &x v\nb: *x\nimage: example.com/a:1\nc: *x\n---\na: &y v\nb: *y\nimage: example.com/w:1\n",
			"line 2" + refused, []string{a, w}},
		{"alias as args", "image: example.com/a:1\nflags: &f [--w=example.com/w:1]\nargs: *f\n",
			"line 3" + refused, []string{a, w}},
		{"alias two levels down in embedded YAML",
			"data:\n  v.yaml: |\n    data:\n      inner: |\n        a: &b {image: example.com/a:1}\n        c: *b\n",
			`line 2 of the YAML embedded at "document:data[\"v.yaml\"]|document:data.inner"` + refused, []string{a}},
		{"alias in embedded YAML with an image key and no image",
			"image: example.com/a:1\ndata:\n  v: |\n    a: &b x\n    c: *b\n    image: \"\"\n", "", []string{a}},
		{"alias to an image mapping", "x: &i {repository: example.com/a, tag: \"1\"}\nimage: *i\n", "line 2" + refused,
			[]string{a}},
		{"image mapping whose parts are merged into it",
			"x: &i {repository: example.com/a, tag: \"1\"}\nimage: {<<: *i}\n", "line 2" + refused, []string{a}},
		{"alias as an image key", "x: &k scalingPodImage\nc: {*k : {name: a}}\n", "line 2" + refused, []string{}},
		{"alias as a key whose anchor has the name of an image key", "x: &image foo\nc: {*image : example.com/a:1}\n",
			"line 2" + refused, []string{a}},
		{"alias after embedded YAML that is refused",
			"data:\n  v: |\n    a: &b {image: example.com/a:1}\n    c: *b\nx: &y v\nz: *y\n",
			`line 2 of the YAML embedded at "document:data.v"` + refused, []string{a}},
		{"alias to embedded YAML with an image", "a: &x |\n  image: example.com/a:1\nb: *x\n", "line 3" + refused,
			[]string{a}},
		{"documents without an image key around one with an image",
			"a: &x v\nb: *x\n---\na: {<<: {b: c}}\n---\nimage: example.com/a:1\n---\n? [a]\n: b\n", "", []string{a}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if tt.err != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "] "+tt.err)
			} else if err != nil || !reflect.DeepEqual(sites, wantSites) {
				t.Errorf("ExtractImageSitesFromYAML() = %v, %v, want %v", sites, err, wantSites)
			}
			set, err := ExtractImageSetFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSetFromYAML() error = %v", err)
			}
			if !slices.Equal(set.Images, tt.set) {
				t.Errorf("ExtractImageSetFromYAML() images = %v, want %v", set.Images, tt.set)
			}
		})
	}
}

// TestExtractImageSitesFromYAML_AliasErrors checks that an alias the image set
// refuses is reported in the same words, not as one that has no site.
func TestExtractImageSitesFromYAML_AliasErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		is   func(error) bool
	}{
		{"cycle in embedded YAML with an image",
			"kind: ConfigMap\ndata:\n  config.yaml: |\n    image: example.com/a:1\n    a: &a [*a]\n", IsYAMLAliasCycle},
		{"runaway aliases", aliasFanOut(40, ""), IsYAMLAliasLimitExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, setErr := ExtractImageSetFromYAML([]byte(tt.in))
			if !tt.is(setErr) {
				t.Fatalf("ExtractImageSetFromYAML() error = %v, not the alias error of the row", setErr)
			}
			_, err := ExtractImageSitesFromYAML([]byte(tt.in))
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, setErr.Error())
		})
	}
}

func TestExtractImageSitesFromYAML_Cases(t *testing.T) {
	const c = "Pod p:spec.containers"
	pod := func(containers string) string {
		return "kind: Pod\nmetadata:\n  name: p\nspec:\n  containers:\n" + containers
	}
	at := func(images ...string) ImageSite { return ImageSite{Images: images} }
	tests := []struct {
		name string
		doc  string
		want map[string]ImageSite
	}{
		{
			name: "elements after ones that do not decode",
			doc: pod(`    - name: c
      image: example.com/app:1
      args: [~, [x], {a: b}, "", example.com/w:1]
      env: [plain, ~, [x], {}, {name: A, name: B}, !!null {name: C}, {value: example.com/e:1}]
`),
			want: map[string]ImageSite{
				c + "[c].image":   at("example.com/app:1"),
				c + "[c].args[4]": {Images: []string{"example.com/w:1"}, Lists: []string{c + "[c].args"}},
				c + "[c].env[6]":  {Images: []string{"example.com/e:1"}, Lists: []string{c + "[c].env"}},
			},
		},
		{
			name: "element named like an index",
			doc: pod(`    - image: example.com/a:1
    - name: "0"
      image: example.com/b:1
`),
			want: map[string]ImageSite{
				c + "[0].image":   {Images: []string{"example.com/a:1"}, Lists: []string{c}},
				c + `["0"].image`: at("example.com/b:1"),
			},
		},
		{
			name: "null names",
			doc: pod(`    - {name: null, image: example.com/a:1}
    - {name: "null", image: example.com/b:1}
`),
			want: map[string]ImageSite{
				c + "[0].image":    {Images: []string{"example.com/a:1"}, Lists: []string{c}},
				c + "[null].image": at("example.com/b:1"),
			},
		},
		{
			name: "null identity fields",
			doc: `apiVersion: ~
kind: null
metadata: {name: null, namespace: ~}
image: example.com/a:1
---
kind: Custom
metadata: {name: "null", namespace: null}
image: example.com/b:1
`,
			want: map[string]ImageSite{
				"document:image":    at("example.com/a:1"),
				"Custom null:image": at("example.com/b:1"),
			},
		},
		{
			name: "keys and names that hold a delimiter",
			doc: `kind: Custom
metadata:
  name: k
spec:
  a.b: {image: example.com/a:1}
  a: {b: {image: example.com/b:1}}
  "": {image: example.com/c:1}
  "x|y": {image: example.com/d:1}
  list:
    - {name: n.1, image: example.com/e:1}
    - {name: "n]", image: example.com/f:1}
`,
			want: map[string]ImageSite{
				`Custom k:spec["a.b"].image`:      at("example.com/a:1"),
				"Custom k:spec.a.b.image":         at("example.com/b:1"),
				`Custom k:spec[""].image`:         at("example.com/c:1"),
				`Custom k:spec["x|y"].image`:      at("example.com/d:1"),
				`Custom k:spec.list["n.1"].image`: at("example.com/e:1"),
				`Custom k:spec.list["n]"].image`:  at("example.com/f:1"),
			},
		},
		{
			name: "identity and key that hold a colon",
			doc:  "kind: ClusterRole\nmetadata:\n  name: system:x\nimage: example.com/a:1\na:b: {image: example.com/b:1}\n",
			want: map[string]ImageSite{
				`"ClusterRole system:x":image`:         at("example.com/a:1"),
				`"ClusterRole system:x":["a:b"].image`: at("example.com/b:1"),
			},
		},
		{
			name: "embedded YAML at one site twice",
			doc: `kind: ConfigMap
data: {v: "kind: Pod\nimage: example.com/a:1\n"}
---
kind: ConfigMap
data: {v: "kind: Pod\nimage: example.com/b:1\n"}
`,
			want: map[string]ImageSite{"ConfigMap:data.v|Pod:image": at("example.com/a:1", "example.com/b:1")},
		},
		{
			name: "two lists in embedded YAML under several indexes",
			doc:  `a: [[["x: [{image: example.com/a:1}]\ny: [{image: example.com/b:1}]"]]]`,
			want: map[string]ImageSite{
				"document:a[0][0][0]|document:x[0].image": {
					Images: []string{"example.com/a:1"},
					Lists:  []string{"document:a", "document:a[0]", "document:a[0][0]", "document:a[0][0][0]|document:x"},
				},
				"document:a[0][0][0]|document:y[0].image": {
					Images: []string{"example.com/b:1"},
					Lists:  []string{"document:a", "document:a[0]", "document:a[0][0]", "document:a[0][0][0]|document:y"},
				},
			},
		},
		{
			name: "embedded text that is not YAML",
			doc:  "image: example.com/a:1\ndata:\n  script: |\n    key: [unclosed\n    more\n",
			want: map[string]ImageSite{"document:image": at("example.com/a:1")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sites, err := ExtractImageSitesFromYAML([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ExtractImageSitesFromYAML() error = %v", err)
			}
			if !reflect.DeepEqual(sites, tt.want) {
				t.Errorf("ExtractImageSitesFromYAML() = %v, want %v", sites, tt.want)
			}
		})
	}
}
