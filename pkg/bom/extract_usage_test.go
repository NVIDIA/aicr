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
	"reflect"
	"testing"
)

// The Nodewright pilot in #4599: one kubectl helper ran only in upgrade and
// delete hooks, beside a controller that runs all the time. Usage is what
// tells the two apart.
func TestExtractImageSetUsage(t *testing.T) {
	const rendered = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
spec:
  template:
    spec:
      containers:
        - name: manager
          image: ghcr.io/example/operator:v1
          env:
            - name: AGENT_IMAGE
              value: ghcr.io/example/agent:v7
---
apiVersion: batch/v1
kind: Job
metadata:
  name: pre-delete
  annotations:
    helm.sh/hook: pre-delete
spec:
  template:
    spec:
      containers:
        - name: kubectl
          image: docker.io/alpine/kubectl:1.36.2
---
apiVersion: batch/v1
kind: Job
metadata:
  name: pre-upgrade
  annotations:
    helm.sh/hook: pre-upgrade
spec:
  template:
    spec:
      containers:
        - name: kubectl
          image: docker.io/alpine/kubectl:1.36.2
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: embedded
data:
  manifest.yaml: |
    apiVersion: v1
    kind: Pod
    metadata:
      name: probe
    spec:
      containers:
        - name: probe
          image: ghcr.io/example/probe:v2
`
	set, err := ExtractImageSetFromYAML([]byte(rendered))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML: %v", err)
	}
	want := map[string][]ImageUse{
		"docker.io/alpine/kubectl:1.36.2": {
			{Kind: "Job", Name: "pre-delete", Hook: "pre-delete"},
			{Kind: "Job", Name: "pre-upgrade", Hook: "pre-upgrade"},
		},
		"ghcr.io/example/agent:v7":    {{Kind: "Deployment", Name: "controller"}},
		"ghcr.io/example/operator:v1": {{Kind: "Deployment", Name: "controller"}},
		"ghcr.io/example/probe:v2":    {{Kind: "Pod", Name: "probe"}},
	}
	if !reflect.DeepEqual(set.Usage, want) {
		t.Errorf("Usage = %+v\nwant %+v", set.Usage, want)
	}
	for _, img := range set.Images {
		if _, ok := set.Usage[img]; !ok {
			t.Errorf("image %s has no usage", img)
		}
	}
}

// A use records the imagePullPolicy of the container that names the image, so
// one document can use an image both ways. The COS driver installer runs a
// node-local image with Never (#4651).
func TestExtractImageSetUsagePullPolicy(t *testing.T) {
	const rendered = `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: nvidia-driver-installer
spec:
  template:
    spec:
      initContainers:
        - name: nvidia-driver-installer
          image: "cos-nvidia-installer:fixed"
          imagePullPolicy: Never
      containers:
        - name: pause
          image: gke.gcr.io/pause:3.10
          imagePullPolicy: IfNotPresent
        - name: same-image-pulled
          image: "cos-nvidia-installer:fixed"
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: embedded
data:
  manifest.yaml: |
    apiVersion: v1
    kind: Pod
    metadata:
      name: probe
    spec:
      containers:
        - name: probe
          image: ghcr.io/example/probe:v2
          imagePullPolicy: Never
---
apiVersion: v1
kind: Pod
metadata:
  generateName: unset-
  name: null
spec:
  containers:
    - name: unset
      image: ghcr.io/example/unset:v3
      imagePullPolicy: null
`
	set, err := ExtractImageSetFromYAML([]byte(rendered))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML: %v", err)
	}
	want := map[string][]ImageUse{
		"cos-nvidia-installer:fixed": {
			{Kind: "DaemonSet", Name: "nvidia-driver-installer"},
			{Kind: "DaemonSet", Name: "nvidia-driver-installer", PullPolicy: "Never"},
		},
		"gke.gcr.io/pause:3.10":    {{Kind: "DaemonSet", Name: "nvidia-driver-installer", PullPolicy: "IfNotPresent"}},
		"ghcr.io/example/probe:v2": {{Kind: "Pod", Name: "probe", PullPolicy: "Never"}},
		"ghcr.io/example/unset:v3": {{Kind: "Pod"}},
	}
	if !reflect.DeepEqual(set.Usage, want) {
		t.Errorf("Usage = %+v\nwant %+v", set.Usage, want)
	}
}

// A container that takes its image or pull policy through a YAML merge key
// records the effective pair: an override on the merging container wins over
// what it inherits.
func TestExtractImageSetUsagePullPolicyMergeKey(t *testing.T) {
	const rendered = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: tools
spec:
  template:
    spec:
      containers:
        - &base
          name: local
          image: registry.example/tool:v1
          imagePullPolicy: Never
        - <<: *base
          name: pulled
          imagePullPolicy: Always
        - <<: *base
          name: also-local
        - <<: *base
          name: other-image
          image: registry.example/other:v2
`
	set, err := ExtractImageSetFromYAML([]byte(rendered))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML: %v", err)
	}
	want := map[string][]ImageUse{
		"registry.example/tool:v1": {
			{Kind: "Deployment", Name: "tools", PullPolicy: "Always"},
			{Kind: "Deployment", Name: "tools", PullPolicy: "Never"},
		},
		"registry.example/other:v2": {{Kind: "Deployment", Name: "tools", PullPolicy: "Never"}},
	}
	if !reflect.DeepEqual(set.Usage, want) {
		t.Errorf("Usage = %+v\nwant %+v", set.Usage, want)
	}
}

// A descriptor that takes image and containerSHA through a merge key deploys
// only the pinned reference, so the inherited tag is not recorded beside it.
func TestExtractImageSetMergedDescriptorKeepsOnlyPinned(t *testing.T) {
	const rendered = `apiVersion: skyhook.nvidia.com/v1alpha1
kind: Package
metadata:
  name: tuning
spec:
  <<:
    image: registry.example/tool:v1
    containerSHA: sha256:1111111111111111111111111111111111111111111111111111111111111111
`
	set, err := ExtractImageSetFromYAML([]byte(rendered))
	if err != nil {
		t.Fatalf("ExtractImageSetFromYAML: %v", err)
	}
	want := []string{"registry.example/tool:v1@sha256:1111111111111111111111111111111111111111111111111111111111111111"}
	if !reflect.DeepEqual(set.Images, want) {
		t.Errorf("Images = %v, want only %v", set.Images, want)
	}
}
