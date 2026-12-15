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
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/chainsaw"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestOLMReadinessHonoursManualPin(t *testing.T) {
	const (
		ns      = "custom-nfd"
		sub     = "nfd"
		old     = "nfd.4.20.0-1"
		pin     = "nfd.4.20.0-2"
		subKind = "Subscription"
		csvKind = "ClusterServiceVersion"
	)

	gate := renderNFDReadiness(t, "Manual", true, nil)
	// Keep negative cases fast while exercising the same assertion execution.
	gate = strings.Replace(gate, "assert: 30s", "assert: 100ms", 1)

	for _, tc := range []struct {
		name, declared, installed, phase, reason string
		wantPass                                 bool
	}{
		{name: "old CSV alone", declared: pin, installed: old},
		{name: "pinned CSV pending", declared: pin, installed: pin, phase: "Pending"},
		{name: "succeeded pin belongs to an older Subscription", declared: pin, installed: old, phase: "Succeeded"},
		{name: "pinned CSV is a copy", declared: pin, installed: pin, phase: "Succeeded", reason: "Copied"},
		{name: "subscription changed", declared: old, installed: pin, phase: "Succeeded"},
		{name: "approved pin succeeded", declared: pin, installed: pin, phase: "Succeeded", wantPass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := olmReadinessFetcher{
				subKind + "/" + ns + "/" + sub: olmResource(subKind, ns, sub, map[string]any{"installedCSV": tc.installed}),
				csvKind + "/" + ns + "/" + old: olmResource(csvKind, ns, old, map[string]any{"phase": "Succeeded"}),
			}
			fetcher[subKind+"/"+ns+"/"+sub]["spec"] = map[string]any{"startingCSV": tc.declared}
			if tc.phase != "" {
				status := map[string]any{"phase": tc.phase}
				if tc.reason != "" {
					status["reason"] = tc.reason
				}
				fetcher[csvKind+"/"+ns+"/"+pin] = olmResource(csvKind, ns, pin, status)
			}
			got := chainsaw.Run(t.Context(), []chainsaw.ComponentAssert{{Name: sub, AssertYAML: gate}}, time.Second, fetcher)
			require.Len(t, got, 1)
			require.Equal(t, tc.wantPass, got[0].Passed, got[0].Output)
		})
	}
}

func TestOLMReadinessPreservesUnpinnedAndExternalTests(t *testing.T) {
	for _, tc := range []struct {
		name, approval string
		pin, external  bool
	}{
		{name: "automatic with a starting version", approval: "Automatic", pin: true},
		{name: "manual without a pin", approval: "Manual"},
		{name: "custom data owns the gate", approval: "Manual", pin: true, external: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const gatePath = "components/nfd-ocp-olm/readiness.yaml"
			stock, err := recipe.GetEmbeddedFS().ReadFile(gatePath)
			require.NoError(t, err)
			if tc.external {
				stock = append(stock, []byte("\n# custom gate\n")...)
			}
			require.Equal(t, string(stock), renderNFDReadiness(t, tc.approval, tc.pin, stock))
		})
	}
}

func renderNFDReadiness(t *testing.T, approval string, pin bool, gate []byte) string {
	t.Helper()
	const component = "nfd-ocp-olm"
	const gatePath = "components/" + component + "/readiness.yaml"
	const subscriptionPath = "components/" + component + "/manifests/subscription.yaml"
	if gate == nil {
		var err error
		gate, err = recipe.GetEmbeddedFS().ReadFile(gatePath)
		require.NoError(t, err)
	}
	subscription, err := recipe.GetEmbeddedFS().ReadFile(subscriptionPath)
	require.NoError(t, err)
	values := map[string]any{
		"namespace": "custom-nfd",
		"subscription": map[string]any{
			"name": "nfd", "channel": "stable", "source": "redhat-operators",
			"sourceNamespace": "openshift-marketplace", "installPlanApproval": approval,
			"pins": map[string]any{"4.20": "nfd.4.20.0-2"},
		},
	}
	if pin {
		values["openshiftVersion"] = "4.20"
	}
	got, _, err := pinOLMReadiness(recipe.ComponentRef{Name: component, Namespace: "custom-nfd"}, gatePath, gate, values,
		map[string][]byte{subscriptionPath: subscription})
	require.NoError(t, err)
	return string(got)
}

func assertStockOLMReadiness(t *testing.T, outDir, component, subscriptionYAML string) string {
	t.Helper()
	gateDir := findNumberedDir(t, outDir, component+"-readiness")
	require.NotEmpty(t, gateDir)
	gate := readTemplateFiles(t, gateDir)[readinessManifestKey]
	require.NotEmpty(t, gate)

	pins := map[string]string{
		"cert-manager-ocp-olm":     "cert-manager-operator.v1.20.1",
		"gpu-operator-ocp-olm":     "gpu-operator-certified.v26.7.3",
		"network-operator-ocp-olm": "nvidia-network-operator.v26.7.1",
	}
	pin, pinned := pins[component]
	if !pinned {
		require.NotContains(t, gate, `resources: ["subscriptions"]`)
		return gate
	}

	var sub olmReadinessSubscription
	require.NoError(t, yaml.Unmarshal([]byte(subscriptionYAML), &sub))
	require.Equal(t, "Manual", sub.Spec.InstallPlanApproval, component)
	require.Equal(t, pin, sub.Spec.StartingCSV, component)
	require.Contains(t, gate, fmt.Sprintf("installedCSV: %q", pin), component)
	require.Contains(t, gate, fmt.Sprintf("resourceNames: [%q]", sub.Metadata.Name), component)
	return gate
}

func TestMake_OCPReadinessWithArgoCD(t *testing.T) {
	criteria := &recipe.Criteria{Service: recipe.CriteriaServiceOCP, Intent: recipe.CriteriaIntentInference}
	result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), criteria)
	require.NoError(t, err)
	b, err := New(WithConfig(config.NewConfig(
		config.WithDeployer(config.DeployerArgoCD),
		config.WithRepoURL("https://example.com/bundles.git"),
		config.WithReadinessHooks(true),
	)))
	require.NoError(t, err)

	dir := t.TempDir()
	_, err = b.Make(t.Context(), result, dir)
	require.NoError(t, err)
	for _, component := range pinnedOLMComponents {
		chart := findNumberedDir(t, dir, component)
		require.NotEmpty(t, chart)
		gate := assertStockOLMReadiness(t, dir, component, readTemplateFiles(t, chart)["subscription.yaml"])
		require.Contains(t, gate, "aicr.run/readiness-test-sha256:")
		require.Contains(t, gate, "argocd.argoproj.io/sync-options: Replace=true,Force=true")
	}
}

func TestMake_OCPReadinessUsesBundleTimePin(t *testing.T) {
	const (
		component = "nfd-ocp-olm"
		release   = "4.20"
		pin       = "nfd.4.20.0-202611210552"
	)
	result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &recipe.Criteria{
		Service: recipe.CriteriaServiceOCP,
		Intent:  recipe.CriteriaIntentInference,
	})
	require.NoError(t, err)
	b, err := New(WithConfig(config.NewConfig(
		config.WithReadinessHooks(true),
		config.WithValueOverrides(map[string]map[string]string{component: {"openshiftVersion": release}}),
	)))
	require.NoError(t, err)
	dir := t.TempDir()
	_, err = b.Make(t.Context(), result, dir)
	require.NoError(t, err)

	chart := findNumberedDir(t, dir, component)
	require.NotEmpty(t, chart)
	// The local chart renders the Subscription before Helm sees install
	// values. Both the Subscription and the gate must contain the literal pin.
	subscription := readTemplateFiles(t, chart)["subscription.yaml"]
	require.NotContains(t, subscription, "{{")
	var sub olmReadinessSubscription
	require.NoError(t, yaml.Unmarshal([]byte(subscription), &sub))
	require.Equal(t, "Manual", sub.Spec.InstallPlanApproval)
	require.Equal(t, pin, sub.Spec.StartingCSV)
	gateDir := findNumberedDir(t, dir, component+"-readiness")
	require.NotEmpty(t, gateDir)
	gate := readTemplateFiles(t, gateDir)[readinessManifestKey]
	require.Contains(t, gate, fmt.Sprintf("installedCSV: %q", pin))

	t.Run("dynamic pin is rejected by the local chart guard", func(t *testing.T) {
		dynamic, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDynamicValues(map[string][]string{component: {"openshiftVersion"}}),
		)))
		require.NoError(t, err)
		_, err = dynamic.Make(t.Context(), result, t.TempDir())
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		require.ErrorContains(t, err, `--dynamic is not supported for component "nfd-ocp-olm"`)
	})
}

func TestOLMReadinessSubscriptionValidation(t *testing.T) {
	const component = "nfd-ocp-olm"
	const gatePath = "components/" + component + "/readiness.yaml"
	const subPath = "components/" + component + "/manifests/subscription.yaml"
	const subscription = `apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: nfd
spec:
  startingCSV: nfd.4.20.0-2
  installPlanApproval: Manual
`
	gate, err := recipe.GetEmbeddedFS().ReadFile(gatePath)
	require.NoError(t, err)
	render := func(yaml string, values map[string]any) (string, error) {
		t.Helper()
		test, _, renderErr := pinOLMReadiness(recipe.ComponentRef{Name: component, Namespace: "release-ns"},
			gatePath, gate, values, map[string][]byte{subPath: []byte(yaml)})
		return string(test), renderErr
	}

	t.Run("missing namespace uses release namespace", func(t *testing.T) {
		test, err := render(subscription, nil)
		require.NoError(t, err)
		require.Equal(t, 2, strings.Count(test, `namespace: "release-ns"`))
	})
	t.Run("invalid CSV", func(t *testing.T) {
		_, err := render(strings.ReplaceAll(subscription, "nfd.4.20.0-2", "Not a CSV"), nil)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
	t.Run("invalid YAML", func(t *testing.T) {
		_, err := render("metadata: [", nil)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		require.ErrorContains(t, err, "decode Subscription")
	})
	t.Run("OpenShift release has no pin", func(t *testing.T) {
		source, err := recipe.GetEmbeddedFS().ReadFile(subPath)
		require.NoError(t, err)
		_, err = render(string(source), map[string]any{
			"openshiftVersion": "4.20",
			"subscription":     map[string]any{"name": "nfd", "channel": "stable", "pins": map[string]any{"4.19": "nfd.4.19.0-1"}},
		})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		require.ErrorContains(t, err, "no NFD build is pinned")
	})
}

type olmReadinessFetcher map[string]map[string]any

func (f olmReadinessFetcher) Fetch(_ context.Context, _, kind, namespace, name string) (map[string]any, error) {
	if obj := f[kind+"/"+namespace+"/"+name]; obj != nil {
		return obj, nil
	}
	return nil, errors.New(errors.ErrCodeNotFound, "fixture resource missing")
}

func (olmReadinessFetcher) List(context.Context, string, string, string, map[string]string) ([]map[string]any, error) {
	return nil, errors.New(errors.ErrCodeInvalidRequest, "expected a named fetch")
}

func olmResource(kind, namespace, name string, status map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"status":     status,
	}
}
