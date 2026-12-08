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

package recipes

import (
	"io/fs"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestPrometheusAdapterExternalMetricsRBACNamesEachMetric checks that each
// prometheus-adapter component's external-metrics ClusterRole lists the
// external metrics it serves by name. The HPA reads an external metric with
// the metric name as the RBAC resource, so a rule whose name is missing from
// rbac.externalMetrics.resources serves a metric no HPA may read, and a "*"
// there is the wildcard CIS 5.1.3 flags.
func TestPrometheusAdapterExternalMetricsRBACNamesEachMetric(t *testing.T) {
	t.Parallel()

	for _, path := range []string{
		"components/prometheus-adapter/values.yaml",
		"components/prometheus-adapter-ocp/values.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			data, err := fs.ReadFile(FS, path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			var values struct {
				Rules struct {
					External []struct {
						Name struct {
							As string `yaml:"as"`
						} `yaml:"name"`
					} `yaml:"external"`
				} `yaml:"rules"`
				RBAC struct {
					ExternalMetrics struct {
						Resources []string `yaml:"resources"`
					} `yaml:"externalMetrics"`
				} `yaml:"rbac"`
			}
			if err := yaml.Unmarshal(data, &values); err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			var served []string
			for i, rule := range values.Rules.External {
				if rule.Name.As == "" {
					t.Errorf("rules.external[%d] has no name.as, so its metric name cannot be listed in rbac.externalMetrics.resources", i)
					continue
				}
				served = append(served, rule.Name.As)
			}
			listed := values.RBAC.ExternalMetrics.Resources
			if slices.Contains(listed, "*") {
				t.Errorf("rbac.externalMetrics.resources contains \"*\"; list the external metrics by name")
			}
			for _, name := range served {
				if !slices.Contains(listed, name) {
					t.Errorf("rbac.externalMetrics.resources does not list %q, which rules.external serves", name)
				}
			}
			for _, name := range listed {
				if name != "*" && !slices.Contains(served, name) {
					t.Errorf("rbac.externalMetrics.resources lists %q, which no rules.external entry serves", name)
				}
			}
		})
	}
}
