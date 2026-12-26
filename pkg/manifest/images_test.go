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

package manifest

import (
	"slices"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestContainerImages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		want    []string
		wantErr bool
	}{
		{name: "pod spec in a workload", body: `apiVersion: apps/v1
kind: DaemonSet
metadata: {name: d}
spec:
  template:
    spec:
      initContainers: [{name: i, image: "init:v1"}]
      containers: [{name: c, image: "main:v1"}, {name: n}]
`, want: []string{"main:v1", "init:v1"}},
		{name: "nested and across documents", body: `apiVersion: v1
kind: Pod
metadata: {name: p}
spec:
  ephemeralContainers: [{name: e, image: "debug:v1"}]
---
apiVersion: trainer.kubeflow.org/v1alpha1
kind: ClusterTrainingRuntime
metadata: {name: r}
spec:
  template:
    spec:
      replicatedJobs:
        - template: {spec: {template: {spec: {containers: [{name: d, image: "daemon:v1@sha256:abc"}]}}}}
`, want: []string{"debug:v1", "daemon:v1@sha256:abc"}},
		{name: "image key outside a container", body: "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c}\ndata: {image: \"x:v1\"}\n"},
		{name: "empty stream", body: ""},
		{name: "not YAML", body: "image: [\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ContainerImages([]byte(tt.body))
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("ContainerImages: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("ContainerImages = %q, want %q", got, tt.want)
			}
		})
	}
}
