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

package recipes

import (
	"io/fs"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/manifest"
)

// TestGPUOperatorOCPDCGMPins renders the gpu-operator-ocp ClusterPolicy with
// its shipped values and checks the OpenShift DCGM operand pin (#4146): both
// operands must render repository, image and a sha256 digest version, because
// a lost field breaks the operator's image lookup and losing all three
// silently restores the installed CSV's exporter.
func TestGPUOperatorOCPDCGMPins(t *testing.T) {
	const component = "gpu-operator-ocp"
	raw, err := fs.ReadFile(FS, "components/"+component+"/values.yaml")
	if err != nil {
		t.Fatalf("read values: %v", err)
	}
	values := map[string]any{}
	if err = yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse values: %v", err)
	}
	content, err := fs.ReadFile(FS, "components/"+component+"/manifests/clusterpolicy.yaml")
	if err != nil {
		t.Fatalf("read ClusterPolicy template: %v", err)
	}
	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName: component,
		Namespace:     "nvidia-gpu-operator",
		ChartName:     component,
		ChartVersion:  "0.0.0",
		Values:        values,
	})
	if err != nil {
		t.Fatalf("render ClusterPolicy: %v", err)
	}
	var policy struct {
		Kind string         `yaml:"kind"`
		Spec map[string]any `yaml:"spec"`
	}
	if err = yaml.Unmarshal(rendered, &policy); err != nil {
		t.Fatalf("decode rendered ClusterPolicy: %v", err)
	}
	if policy.Kind != "ClusterPolicy" {
		t.Fatalf("rendered kind = %q, want ClusterPolicy", policy.Kind)
	}

	repository := regexp.MustCompile(`^[a-z0-9.-]+(/[a-z0-9._-]+)+$`)
	digest := regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	tests := []struct {
		operand string
		image   string
	}{
		{operand: "dcgm", image: "dcgm"},
		{operand: "dcgmExporter", image: "dcgm-exporter"},
	}
	for _, tt := range tests {
		t.Run(tt.operand, func(t *testing.T) {
			spec, ok := policy.Spec[tt.operand].(map[string]any)
			if !ok {
				t.Fatalf("rendered ClusterPolicy has no spec.%s", tt.operand)
			}
			if got, _ := spec["repository"].(string); !repository.MatchString(got) {
				t.Errorf("spec.%s.repository = %q, want a registry path", tt.operand, got)
			}
			if got, _ := spec["image"].(string); got != tt.image {
				t.Errorf("spec.%s.image = %q, want %q", tt.operand, got, tt.image)
			}
			if got, _ := spec["version"].(string); !digest.MatchString(got) {
				t.Errorf("spec.%s.version = %q, want a sha256 digest", tt.operand, got)
			}
		})
	}
}
