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

type prometheusAdapterRule struct {
	Name struct {
		As string `yaml:"as"`
	} `yaml:"name"`
}

// TestPrometheusAdapterMetricsRBACNamesEachMetric checks that each
// prometheus-adapter component's metrics ClusterRoles list the metrics it
// serves by name. The API server checks an external metric read against the
// metric name as the RBAC resource, and a pod's custom metric read against
// pods/<metric>, so a served metric missing from its list cannot be read
// through that role, and a "*" there is the wildcard CIS 5.1.3 flags.
func TestPrometheusAdapterMetricsRBACNamesEachMetric(t *testing.T) {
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
					Custom   []prometheusAdapterRule `yaml:"custom"`
					External []prometheusAdapterRule `yaml:"external"`
				} `yaml:"rules"`
				RBAC struct {
					CustomMetrics struct {
						Resources []string `yaml:"resources"`
					} `yaml:"customMetrics"`
					ExternalMetrics struct {
						Resources []string `yaml:"resources"`
					} `yaml:"externalMetrics"`
				} `yaml:"rbac"`
			}
			if err := yaml.Unmarshal(data, &values); err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			checkPrometheusAdapterRBACNames(t, "rules.custom", values.Rules.Custom,
				"rbac.customMetrics.resources", values.RBAC.CustomMetrics.Resources, "pods/")
			checkPrometheusAdapterRBACNames(t, "rules.external", values.Rules.External,
				"rbac.externalMetrics.resources", values.RBAC.ExternalMetrics.Resources, "")
		})
	}
}

// checkPrometheusAdapterRBACNames fails when listed and the names rules serve,
// each with prefix, differ, or when listed contains "*".
func checkPrometheusAdapterRBACNames(t *testing.T, rulesPath string, rules []prometheusAdapterRule, listPath string, listed []string, prefix string) {
	t.Helper()

	var served []string
	for i, rule := range rules {
		if rule.Name.As == "" {
			t.Errorf("%s[%d] has no name.as, so its metric name cannot be listed in %s", rulesPath, i, listPath)
			continue
		}
		served = append(served, prefix+rule.Name.As)
	}
	if slices.Contains(listed, "*") {
		t.Errorf("%s contains \"*\"; list the metrics by name", listPath)
	}
	for _, name := range served {
		if !slices.Contains(listed, name) {
			t.Errorf("%s does not list %q, which %s serves", listPath, name, rulesPath)
		}
	}
	for _, name := range listed {
		if name != "*" && !slices.Contains(served, name) {
			t.Errorf("%s lists %q, which no %s entry serves", listPath, name, rulesPath)
		}
	}
}
