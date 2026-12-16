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
	stderrors "errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/chainsaw"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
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
	got, _, err := pinOLMReadiness(t.Context(), recipe.ComponentRef{Name: component, Namespace: "custom-nfd"}, gatePath, gate, values,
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

func TestMake_OCPReadinessWithDeployers(t *testing.T) {
	for _, deployer := range []config.DeployerType{config.DeployerArgoCD, config.DeployerArgoCDHelm, config.DeployerTerraform} {
		t.Run(string(deployer), func(t *testing.T) {
			criteria := &recipe.Criteria{Service: recipe.CriteriaServiceOCP, Intent: recipe.CriteriaIntentInference}
			result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), criteria)
			require.NoError(t, err)
			b, err := New(WithConfig(config.NewConfig(
				config.WithDeployer(deployer),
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
				if deployer == config.DeployerArgoCD || deployer == config.DeployerArgoCDHelm {
					require.Contains(t, gate, "aicr.run/readiness-test-sha256:")
					require.Contains(t, gate, "argocd.argoproj.io/sync-options: Replace=true,Force=true")
				}
			}
		})
	}
}

func TestMake_OCPCertManagerReadiness(t *testing.T) {
	const component = certManagerOLMComponent
	for _, tc := range []struct {
		name, approval          string
		renamed, custom, copied bool
	}{
		{name: "built-in Automatic gate", approval: "Automatic"},
		{name: "built-in Automatic gate with renamed Subscription", approval: "Automatic", renamed: true},
		{name: "custom gate with Manual pin", approval: "Manual", renamed: true, custom: true},
		{name: "modified copy of fallback with Manual pin", approval: "Manual", renamed: true, copied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &recipe.Criteria{
				Service: recipe.CriteriaServiceOCP,
				Intent:  recipe.CriteriaIntentInference,
			})
			require.NoError(t, err)
			name, namespace := "openshift-cert-manager-operator", "cert-manager-operator"
			if tc.renamed {
				name, namespace = "custom-cert-manager", "custom-operator-ns"
				files := map[string][]byte{
					recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML),
					"components/" + component + "/manifests/subscription.yaml": fmt.Appendf(nil, `apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: %s
  namespace: %s
spec:
  installPlanApproval: %s
  startingCSV: cert-manager-operator.v1.20.1
`, name, namespace, tc.approval),
				}
				if tc.custom {
					files["components/"+component+"/readiness.yaml"] = fmt.Appendf(nil, `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: custom-cert-manager
spec:
  steps:
    - try:
        - assert:
            resource:
              apiVersion: operators.coreos.com/v1alpha1
              kind: Subscription
              metadata:
                name: %s
                namespace: %s
              status:
                (installedCSV != ''): true
`, name, namespace)
				}
				if tc.copied {
					path := "components/" + component + "/readiness.yaml"
					fallback, readErr := recipe.GetEmbeddedFS().ReadFile(path)
					require.NoError(t, readErr)
					files[path] = append(fallback, []byte("\n# copied fallback override\n")...)
				}
				result.BindDataProvider(dataDirProvider(t, providertest.WriteDir(t, files)))
			}

			b, err := New(WithConfig(config.NewConfig(
				config.WithReadinessHooks(true),
				config.WithValueOverrides(map[string]map[string]string{component: {"subscription.installPlanApproval": tc.approval}}),
			)))
			require.NoError(t, err)
			dir := t.TempDir()
			_, err = b.Make(t.Context(), result, dir)
			require.NoError(t, err)

			chart := findNumberedDir(t, dir, component)
			subscription := readTemplateFiles(t, chart)["subscription.yaml"]
			var sub olmReadinessSubscription
			require.NoError(t, yaml.Unmarshal([]byte(subscription), &sub))
			require.Equal(t, tc.approval, sub.Spec.InstallPlanApproval)
			require.Equal(t, name, sub.Metadata.Name)
			require.Equal(t, namespace, sub.Metadata.Namespace)

			gateDir := findNumberedDir(t, dir, component+"-readiness")
			gate := readTemplateFiles(t, gateDir)[readinessManifestKey]
			require.Contains(t, gate, fmt.Sprintf("kind: Role\nmetadata:\n  name: %s-readiness-gate-%s\n  namespace: %q", component, "cert-manager-operator", namespace))
			require.Contains(t, gate, fmt.Sprintf("resourceNames: [%q]\n    verbs: [\"get\"]", name))
			var testYAML string
			decoder := yaml.NewDecoder(strings.NewReader(gate))
			for {
				var doc struct {
					Kind string            `yaml:"kind"`
					Data map[string]string `yaml:"data"`
				}
				err := decoder.Decode(&doc)
				if stderrors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				if doc.Kind == "ConfigMap" {
					testYAML = doc.Data[component+".yaml"]
					break
				}
			}
			require.NotEmpty(t, testYAML)
			require.Contains(t, testYAML, "(installedCSV != ''): true")
			require.NotContains(t, testYAML, "installedCSV: ")
			fetcher := olmReadinessFetcher{
				"Subscription/" + namespace + "/" + name:                                olmResource("Subscription", namespace, name, map[string]any{"installedCSV": "cert-manager-operator.v1.20.1"}),
				"ClusterServiceVersion/" + namespace + "/cert-manager-operator.v1.20.1": olmResource("ClusterServiceVersion", namespace, "cert-manager-operator.v1.20.1", map[string]any{"phase": "Succeeded"}),
			}
			results := chainsaw.Run(t.Context(), []chainsaw.ComponentAssert{{Name: name, AssertYAML: testYAML}}, time.Second, olmFallbackFetcher{fetcher})
			require.Len(t, results, 1)
			require.True(t, results[0].Passed, results[0].Output)
		})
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

func TestCertManagerReadinessRequiresSubscription(t *testing.T) {
	const path = "components/" + certManagerOLMComponent + "/readiness.yaml"
	gate, err := recipe.GetEmbeddedFS().ReadFile(path)
	require.NoError(t, err)
	ref := recipe.ComponentRef{Name: certManagerOLMComponent, Namespace: certManagerOLMComponent}
	_, _, err = pinOLMReadiness(t.Context(), ref, path, gate, nil, nil)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	require.ErrorContains(t, err, "requires a Subscription")
}

func TestCopiedCertManagerReadinessTemplates(t *testing.T) {
	const gatePath = "components/" + certManagerOLMComponent + "/readiness.yaml"
	const subscription = `apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: custom-cert-manager
  namespace: custom-operator-ns
`
	const nameField = `{{ (index .Values "cert-manager-ocp-olm").subscriptionName }}`
	const namespaceField = `{{ (index .Values "cert-manager-ocp-olm").subscriptionNamespace }}`
	ref := recipe.ComponentRef{Name: certManagerOLMComponent, Namespace: "release-ns"}
	manifests := map[string][]byte{
		"components/" + certManagerOLMComponent + "/manifests/subscription.yaml": []byte(subscription),
	}

	for _, tc := range []struct {
		name, gate, want, wantError string
		withoutSubscription         bool
	}{
		{name: "name field only", gate: "name: " + nameField, want: "name: custom-cert-manager"},
		{name: "namespace field only", gate: "namespace: " + namespaceField, want: "namespace: custom-operator-ns"},
		{
			name: "component values are retained",
			gate: nameField + ` {{ (index .Values "cert-manager-ocp-olm").customValue }}`,
			want: "custom-cert-manager retained",
		},
		{
			name: "missing Subscription", gate: "name: " + nameField,
			wantError: "requires a Subscription", withoutSubscription: true,
		},
		{
			name: "template error", gate: nameField + ` {{ fail "copied gate failed" }}`,
			wantError: "copied gate failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := manifests
			if tc.withoutSubscription {
				input = nil
			}
			values := map[string]any{"customValue": "retained"}
			got, target, err := pinOLMReadiness(t.Context(), ref, gatePath, []byte(tc.gate), values, input)
			require.Equal(t, map[string]any{"customValue": "retained"}, values)
			if tc.wantError != "" {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
			require.NotNil(t, target)
			require.Equal(t, "custom-cert-manager", target.Name)
			require.Equal(t, "custom-operator-ns", target.Namespace)
		})
	}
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
		test, _, renderErr := pinOLMReadiness(t.Context(), recipe.ComponentRef{Name: component, Namespace: "release-ns"},
			gatePath, gate, values, map[string][]byte{subPath: []byte(yaml)})
		return string(test), renderErr
	}

	t.Run("missing namespace uses release namespace", func(t *testing.T) {
		test, err := render(subscription, nil)
		require.NoError(t, err)
		require.Equal(t, 2, strings.Count(test, `namespace: "release-ns"`))
	})
	t.Run("Subscription follows a different kind at another path", func(t *testing.T) {
		const other = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: relevant-config\n"
		test, target, err := pinOLMReadiness(t.Context(), recipe.ComponentRef{Name: component, Namespace: "release-ns"},
			gatePath, gate, nil, map[string][]byte{
				subPath: []byte(other),
				"components/" + component + "/manifests/olm.yaml": []byte(other + "---\n" + subscription),
			})
		require.NoError(t, err)
		require.Contains(t, string(test), `installedCSV: "nfd.4.20.0-2"`)
		require.Equal(t, "nfd", target.Name)
		require.Equal(t, "release-ns", target.Namespace)
	})
	t.Run("Subscription kind in another API group is ignored", func(t *testing.T) {
		unrelated := strings.Replace(subscription, "operators.coreos.com/v1alpha1", "example.com/v1alpha1", 1)
		test, err := render(unrelated+"---\n"+subscription, nil)
		require.NoError(t, err)
		require.Contains(t, test, `installedCSV: "nfd.4.20.0-2"`)
	})
	t.Run("cancelled manifest scan", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		ref := recipe.ComponentRef{Name: component, Namespace: "release-ns"}
		_, err := findOLMReadinessSubscription(ctx, ref, nil, map[string][]byte{subPath: []byte(subscription)})
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
		require.ErrorContains(t, err, "finding Subscription")
	})
	t.Run("multiple Subscriptions are ambiguous", func(t *testing.T) {
		_, err := render(subscription+"---\n"+subscription, nil)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		require.ErrorContains(t, err, "multiple Subscriptions")
	})
	for _, tc := range []struct {
		name, definition, want string
	}{
		{"invalid CSV", strings.ReplaceAll(subscription, "nfd.4.20.0-2", "Not a CSV"), "invalid Subscription startingCSV"},
		{"invalid name", strings.ReplaceAll(subscription, "name: nfd", "name: Invalid"), "invalid Subscription name or namespace"},
		{"invalid namespace", strings.ReplaceAll(subscription, "name: nfd", "name: nfd\n  namespace: bad.namespace"), "invalid Subscription name or namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := render(tc.definition, nil)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			require.ErrorContains(t, err, tc.want)
		})
	}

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

type olmFallbackFetcher struct {
	olmReadinessFetcher
}

func (f olmFallbackFetcher) List(_ context.Context, _, kind, namespace string, _ map[string]string) ([]map[string]any, error) {
	var result []map[string]any
	for key, resource := range f.olmReadinessFetcher {
		if strings.HasPrefix(key, kind+"/"+namespace+"/") {
			result = append(result, resource)
		}
	}
	return result, nil
}

func olmResource(kind, namespace, name string, status map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"status":     status,
	}
}
