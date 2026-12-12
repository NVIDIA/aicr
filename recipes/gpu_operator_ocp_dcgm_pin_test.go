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
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestGPUOperatorOCPDCGMPins guards the OpenShift DCGM operand pin (#4146).
// It is a static check, not a render: the gpu-operator-ocp ClusterPolicy
// template must emit repository, image and version for both operands, and the
// shipped values must set a sha256 digest version for each, so a dropped field
// cannot silently restore the CSV's default exporter.
func TestGPUOperatorOCPDCGMPins(t *testing.T) {
	policy, err := os.ReadFile("components/gpu-operator-ocp/manifests/clusterpolicy.yaml")
	if err != nil {
		t.Fatalf("read ClusterPolicy template: %v", err)
	}
	values, err := os.ReadFile("components/gpu-operator-ocp/values.yaml")
	if err != nil {
		t.Fatalf("read values: %v", err)
	}
	for _, operand := range []string{"dcgm", "dcgmExporter"} {
		t.Run(operand, func(t *testing.T) {
			for _, field := range []string{"repository", "image", "version"} {
				want := field + ": {{ $v." + operand + "." + field + " }}"
				if !strings.Contains(string(policy), want) {
					t.Errorf("ClusterPolicy template does not render %q", want)
				}
			}
			block := regexp.MustCompile(`(?ms)^` + operand + `:\n(.*?)(?:^[^\s#]|\z)`).FindSubmatch(values)
			if block == nil {
				t.Fatalf("values.yaml has no %s block", operand)
			}
			for field, re := range map[string]string{
				"repository": `(?m)^  repository: \S+`,
				"image":      `(?m)^  image: \S+`,
				"version":    `(?m)^  version: sha256:[0-9a-f]{64}\b`,
			} {
				if !regexp.MustCompile(re).Match(block[1]) {
					t.Errorf("values.yaml %s.%s is not set (version must be a sha256 digest)", operand, field)
				}
			}
		})
	}
}
