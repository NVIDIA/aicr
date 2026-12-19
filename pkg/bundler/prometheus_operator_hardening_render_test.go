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
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

// prometheusOperator names the operator's ClusterRole and Deployment that
// kube-prometheus-stack renders under AICR's fullnameOverride.
const prometheusOperator = "kube-prometheus-operator"

// serviceAccountTokenType is the type of a long-lived service account token
// Secret.
const serviceAccountTokenType = "kubernetes.io/service-account-token"

// TestPrometheusOperatorHardeningRenders renders the pinned
// kube-prometheus-stack chart with a bundle's values from six stock recipe
// families (kind, eks-dynamo, eks-runai, aks-dynamo, gke-dynamo and
// nvke-training) and checks that:
//   - the operator's ClusterRole names every API group, resource and verb it
//     grants, as CIS Kubernetes Benchmark 5.1.3 asks;
//   - no service account token Secret renders
//     (prometheus.serviceAccount.createTokenSecret);
//   - the operator's Secret watch still leaves those tokens out
//     (prometheusOperator.secretFieldSelector).
//
// Pulls the chart over the network, so -short skips it.
func TestPrometheusOperatorHardeningRenders(t *testing.T) {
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
			manifests := stackManifests(t, renderStockStackChart(t, &family.criteria))
			assertOperatorRulesNameEverything(t, manifests)
			assertNoServiceAccountTokenSecret(t, manifests)
			assertOperatorSkipsServiceAccountTokens(t, manifests)
		})
	}
}

// assertOperatorRulesNameEverything fails when the operator's ClusterRole is
// missing, has no rules, or grants a wildcard.
func assertOperatorRulesNameEverything(t *testing.T, manifests []stackManifest) {
	t.Helper()
	idx := slices.IndexFunc(manifests, func(m stackManifest) bool {
		return m.Kind == "ClusterRole" && m.Metadata.Name == prometheusOperator
	})
	if idx < 0 {
		t.Errorf("chart renders no ClusterRole %s", prometheusOperator)
		return
	}
	rules := manifests[idx].Rules
	if len(rules) == 0 {
		t.Errorf("ClusterRole %s has no rules", prometheusOperator)
	}
	for i, rule := range rules {
		for field, values := range map[string][]string{
			"apiGroups":       rule.APIGroups,
			"resources":       rule.Resources,
			"verbs":           rule.Verbs,
			"nonResourceURLs": rule.NonResourceURLs,
		} {
			// RBAC also treats "*" inside a value as a wildcard, as in
			// "*/scale" or "/healthz/*".
			if slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, "*") }) {
				t.Errorf("ClusterRole %s rules[%d].%s = %v, want no wildcard",
					prometheusOperator, i, field, values)
			}
		}
	}
}

// assertNoServiceAccountTokenSecret fails on any rendered service account
// token Secret.
func assertNoServiceAccountTokenSecret(t *testing.T, manifests []stackManifest) {
	t.Helper()
	for _, m := range manifests {
		if m.Kind == "Secret" && m.Type == serviceAccountTokenType {
			t.Errorf("chart renders Secret %s of type %s, want none", m.Metadata.Name, serviceAccountTokenType)
		}
	}
}

// assertOperatorSkipsServiceAccountTokens fails unless the operator
// Deployment passes exactly one --secret-field-selector and it excludes
// service account token Secrets.
func assertOperatorSkipsServiceAccountTokens(t *testing.T, manifests []stackManifest) {
	t.Helper()
	const flag = "--secret-field-selector="
	idx := slices.IndexFunc(manifests, func(m stackManifest) bool {
		return m.Kind == "Deployment" && m.Metadata.Name == prometheusOperator
	})
	if idx < 0 {
		t.Errorf("chart renders no Deployment %s", prometheusOperator)
		return
	}
	var selectors []string
	for _, c := range manifests[idx].Spec.Template.Spec.Containers {
		for _, arg := range c.Args {
			if selector, ok := strings.CutPrefix(arg, flag); ok {
				selectors = append(selectors, selector)
			}
		}
	}
	if len(selectors) != 1 {
		t.Errorf("Deployment %s passes %s %d times (%v), want once", prometheusOperator, flag, len(selectors), selectors)
		return
	}
	if !slices.Contains(strings.Split(selectors[0], ","), "type!="+serviceAccountTokenType) {
		t.Errorf("Deployment %s passes %s%s, want it to exclude type %s",
			prometheusOperator, flag, selectors[0], serviceAccountTokenType)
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

// stackManifest holds the fields of a rendered kube-prometheus-stack object
// that TestPrometheusOperatorHardeningRenders reads.
type stackManifest struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Type  string       `yaml:"type"`
	Rules []policyRule `yaml:"rules"`
	Spec  struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Args []string `yaml:"args"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// stackManifests decodes every object in the rendered chart.
func stackManifests(t *testing.T, rendered []byte) []stackManifest {
	t.Helper()
	var manifests []stackManifest
	dec := yaml.NewDecoder(bytes.NewReader(rendered))
	for {
		var m stackManifest
		if err := dec.Decode(&m); err != nil {
			if stderrors.Is(err, io.EOF) {
				return manifests
			}
			t.Fatalf("decode rendered chart: %v", err)
		}
		manifests = append(manifests, m)
	}
}
