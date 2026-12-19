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
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/manifest"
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

// prometheusAdapterOCPBinding is the part of prometheus-adapter-ocp's
// rendered ClusterRoleBinding the tests below read.
type prometheusAdapterOCPBinding struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Subjects []struct {
		Kind      string `yaml:"kind"`
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"subjects"`
}

// renderPrometheusAdapterOCPBinding renders prometheus-adapter-ocp's
// ClusterRoleBinding with the component's values as Helm renders it, and
// returns it with the ServiceAccount name the values set.
func renderPrometheusAdapterOCPBinding(t *testing.T) (prometheusAdapterOCPBinding, string) {
	t.Helper()

	const component = "prometheus-adapter-ocp"
	data, err := fs.ReadFile(FS, "components/"+component+"/values.yaml")
	if err != nil {
		t.Fatalf("read values: %v", err)
	}
	values := map[string]any{}
	if unmarshalErr := yaml.Unmarshal(data, &values); unmarshalErr != nil {
		t.Fatalf("parse values: %v", unmarshalErr)
	}
	serviceAccount, _ := values["serviceAccount"].(map[string]any)
	if serviceAccount["create"] == false {
		t.Fatal("values set serviceAccount.create: false; the binding's subject would not exist")
	}
	name, _ := serviceAccount["name"].(string)

	content, err := fs.ReadFile(FS, "components/"+component+"/manifests/rbac.yaml")
	if err != nil {
		t.Fatalf("read rbac.yaml: %v", err)
	}
	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName:  component,
		Namespace:      "monitoring",
		ChartName:      component + "-post",
		ChartVersion:   "0.0.0",
		Values:         values,
		SprigDefault:   true,
		HelmMissingKey: true,
	})
	if err != nil {
		t.Fatalf("render rbac.yaml as Helm renders it: %v", err)
	}
	var binding prometheusAdapterOCPBinding
	if unmarshalErr := yaml.Unmarshal(rendered, &binding); unmarshalErr != nil {
		t.Fatalf("decode rendered rbac.yaml: %v", unmarshalErr)
	}
	if binding.Kind != "ClusterRoleBinding" {
		t.Fatalf("rendered %s, want ClusterRoleBinding", binding.Kind)
	}
	return binding, name
}

// TestPrometheusAdapterOCPMonitoringViewBindsAdapterServiceAccount checks
// that prometheus-adapter-ocp's ClusterRoleBinding names the ServiceAccount
// the chart creates. The values must name that ServiceAccount: the chart
// otherwise derives it from the release name, which differs between
// deployers, and Thanos Querier rejects the adapter when the binding names
// any other.
func TestPrometheusAdapterOCPMonitoringViewBindsAdapterServiceAccount(t *testing.T) {
	t.Parallel()

	binding, name := renderPrometheusAdapterOCPBinding(t)
	if name == "" {
		t.Error("values do not set serviceAccount.name")
	}
	if len(binding.Subjects) != 1 {
		t.Fatalf("rendered %d subjects, want one", len(binding.Subjects))
	}
	subject := binding.Subjects[0]
	if subject.Kind != "ServiceAccount" || subject.Name != name || subject.Namespace != "monitoring" {
		t.Errorf("subject = %+v, want ServiceAccount monitoring/%s", subject, name)
	}
}

// TestPrometheusAdapterOCPMonitoringViewIsReleaseMember checks that
// prometheus-adapter-ocp's ClusterRoleBinding is not a Helm hook. Helm does
// not record a hook's object in the release, so uninstalling the release
// would leave the binding granting the adapter's ServiceAccount read access
// to OpenShift monitoring. The flux deployer copies recipe manifests into
// its charts with their annotations, so a hook here survives to the cluster.
func TestPrometheusAdapterOCPMonitoringViewIsReleaseMember(t *testing.T) {
	t.Parallel()

	binding, _ := renderPrometheusAdapterOCPBinding(t)
	for key := range binding.Metadata.Annotations {
		if strings.HasPrefix(key, "helm.sh/hook") {
			t.Errorf("binding carries %s; a hook's object is not removed when the release is uninstalled", key)
		}
	}
}
