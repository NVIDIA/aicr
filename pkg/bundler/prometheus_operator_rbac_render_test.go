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

package bundler

import (
	"bytes"
	stderrors "errors"
	"io"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

// prometheusOperatorClusterRole is the ClusterRole kube-prometheus-stack
// renders for the operator under AICR's fullnameOverride.
const prometheusOperatorClusterRole = "kube-prometheus-operator"

// TestPrometheusOperatorClusterRoleHasNoWildcards renders the pinned
// kube-prometheus-stack chart with a bundle's values from each stock recipe
// family and checks that the operator's ClusterRole names every API group,
// resource and verb it grants, as CIS Kubernetes Benchmark 5.1.3 asks.
//
// Pulls the chart over the network, so -short skips it.
func TestPrometheusOperatorClusterRoleHasNoWildcards(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live chart-render integration test in short mode")
	}
	helmtest.RequireBinary(t)

	families := []struct {
		name     string
		criteria recipe.Criteria
	}{
		{"kind", recipe.Criteria{
			Service: recipe.CriteriaServiceKind, Accelerator: recipe.CriteriaAcceleratorAny,
			Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSAny, Platform: recipe.CriteriaPlatformAny,
		}},
		{"eks-dynamo", recipe.Criteria{
			Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100,
			Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSUbuntu, Platform: recipe.CriteriaPlatformDynamo,
		}},
		{"eks-runai", recipe.Criteria{
			Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100,
			Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSUbuntu, Platform: recipe.CriteriaPlatformRunai,
		}},
		{"aks-dynamo", recipe.Criteria{
			Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100,
			Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSUbuntu, Platform: recipe.CriteriaPlatformDynamo,
		}},
		{"gke-dynamo", recipe.Criteria{
			Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorGB200,
			Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSCOS, Platform: recipe.CriteriaPlatformDynamo,
		}},
		{"nvke-training", recipe.Criteria{
			Service: recipe.CriteriaServiceNVKE, Accelerator: recipe.CriteriaAcceleratorGB200,
			Intent: recipe.CriteriaIntentTraining, OS: recipe.CriteriaOSUbuntu, Platform: recipe.CriteriaPlatformAny,
		}},
	}
	for _, family := range families {
		t.Run(family.name, func(t *testing.T) {
			rendered := renderStockStackChart(t, &family.criteria)
			rules, found := clusterRoleRules(t, rendered, prometheusOperatorClusterRole)
			if !found {
				t.Fatalf("chart renders no ClusterRole %s", prometheusOperatorClusterRole)
			}
			if len(rules) == 0 {
				t.Fatalf("ClusterRole %s has no rules", prometheusOperatorClusterRole)
			}
			for i, rule := range rules {
				for field, values := range map[string][]string{
					"apiGroups":       rule.APIGroups,
					"resources":       rule.Resources,
					"verbs":           rule.Verbs,
					"nonResourceURLs": rule.NonResourceURLs,
				} {
					if slices.Contains(values, "*") {
						t.Errorf("ClusterRole %s rules[%d].%s = %v, want no wildcard",
							prometheusOperatorClusterRole, i, field, values)
					}
				}
			}
		})
	}
}

// policyRule holds the fields of an rbac.authorization.k8s.io/v1 PolicyRule
// that can carry a wildcard.
type policyRule struct {
	APIGroups       []string `yaml:"apiGroups"`
	Resources       []string `yaml:"resources"`
	Verbs           []string `yaml:"verbs"`
	NonResourceURLs []string `yaml:"nonResourceURLs"`
}

// clusterRoleRules returns the rules of the ClusterRole named name in the
// rendered chart, and whether the chart renders it.
func clusterRoleRules(t *testing.T, rendered []byte, name string) ([]policyRule, bool) {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader(rendered))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Rules []policyRule `yaml:"rules"`
		}
		if err := dec.Decode(&doc); err != nil {
			if stderrors.Is(err, io.EOF) {
				return nil, false
			}
			t.Fatalf("decode rendered chart: %v", err)
		}
		if doc.Kind == "ClusterRole" && doc.Metadata.Name == name {
			return doc.Rules, true
		}
	}
}
