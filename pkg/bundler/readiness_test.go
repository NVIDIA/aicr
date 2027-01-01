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
	"cmp"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	stderrors "errors"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const validReadinessTestYAML = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: gpu-operator-readiness
`

func TestGateImage(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"explicit v-prefixed version", "v1.2.3", "ghcr.io/nvidia/aicr-gate:v1.2.3"},
		{"release version without v prefix", "0.13.0", "ghcr.io/nvidia/aicr-gate:v0.13.0"},
		{"empty falls back to dev", "", "ghcr.io/nvidia/aicr-gate:dev"},
		{"dev stays dev", "dev", "ghcr.io/nvidia/aicr-gate:dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &DefaultBundler{Config: config.NewConfig(config.WithVersion(tt.version))}
			if got := b.gateImage(); got != tt.want {
				t.Errorf("gateImage() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateReadinessTestYAML(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"valid", validReadinessTestYAML, false},
		{"wrong kind", "apiVersion: chainsaw.kyverno.io/v1alpha1\nkind: Policy\n", true},
		{"wrong apiVersion", "apiVersion: v1\nkind: Test\n", true},
		{"invalid yaml", ":\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateReadinessTestYAML("gpu-operator", []byte(tt.yaml))
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateReadinessTestYAML() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				var se *aicrerrors.StructuredError
				if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeInvalidRequest {
					t.Fatalf("want ErrCodeInvalidRequest, got %v", err)
				}
			}
		})
	}
}

func TestCollectComponentReadiness(t *testing.T) {
	tmpData := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:                        []byte(providertest.EmptyRegistryYAML),
		"components/gpu-operator/" + readinessFileName: []byte(validReadinessTestYAML),
	})

	layered := dataDirProvider(t, tmpData)
	rr := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
	}
	rr.BindDataProvider(layered)

	t.Run("disabled returns empty", func(t *testing.T) {
		b, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), rr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %d entries, want 0", len(got))
		}
	})

	t.Run("enabled collects manifest", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerArgoCD),
			config.WithVersion("0.13.0"),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), rr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		manifests, ok := got["gpu-operator"]
		if !ok {
			t.Fatal("gpu-operator readiness missing")
		}
		body, ok := manifests[readinessManifestKey]
		if !ok {
			t.Fatal("readiness manifest key missing")
		}
		s := string(body)
		_, job, found := strings.Cut(s, "\nkind: Job\n")
		if !found || !strings.Contains(job, "\n  name: gpu-operator-readiness-gate-") {
			t.Errorf("missing revisioned Job name:\n%s", s)
		}
		if !strings.Contains(s, "ghcr.io/nvidia/aicr-gate:v0.13.0") {
			t.Errorf("missing normalized gate image tag:\n%s", s)
		}
	})

	systemScheduling := []config.Option{
		config.WithReadinessHooks(true),
		config.WithDeployer(config.DeployerArgoCDHelm),
		config.WithSystemNodeSelector(map[string]string{"node.dgxc.nvidia.com/dedicated": "system-workload"}),
		config.WithSystemNodeTolerations([]corev1.Toleration{
			{Operator: corev1.TolerationOpExists},
			{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		}),
	}
	// literalSystemPlacement omits systemScheduling's keyless toleration.
	literalSystemPlacement := []string{
		"      nodeSelector:\n        node.dgxc.nvidia.com/dedicated: system-workload\n",
		"      tolerations:\n      - effect: NoSchedule\n        key: CriticalAddonsOnly\n        operator: Exists\n      containers:\n",
	}

	t.Run("component scheduling paths place the gate from values", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(systemScheduling...)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), rr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		body := string(got["gpu-operator"][readinessManifestKey])
		for _, want := range []string{
			"      # nodeSelector from operator.nodeSelector {{`",
			"      # tolerations from operator.tolerations {{`",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("gate manifest missing %q:\n%s", want, body)
			}
		}
		for _, literal := range literalSystemPlacement {
			if strings.Contains(body, literal) {
				t.Errorf("gate manifest carries bundle-level placement %q:\n%s", literal, body)
			}
		}
	})

	t.Run("bundle system scheduling places a gate whose component declares none", func(t *testing.T) {
		olm := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator-ocp-olm", Namespace: "nvidia-gpu-operator"}},
		}
		olm.BindDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""))
		b, err := New(WithConfig(config.NewConfig(systemScheduling...)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), olm, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		body := string(got["gpu-operator-ocp-olm"][readinessManifestKey])
		for _, want := range literalSystemPlacement {
			if !strings.Contains(body, want) {
				t.Errorf("gate manifest missing %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, ".Values") {
			t.Errorf("gate manifest must not read values for a component without scheduling paths:\n%s", body)
		}
	})

	// The error names the user's input as its source, not readiness.yaml. New
	// rejects the value, and the gate rejects it again when New is bypassed.
	t.Run("invalid system node scheduling names its source", func(t *testing.T) {
		cfg := config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerHelm),
			config.WithSystemNodeTolerations([]corev1.Toleration{{
				Key: "dedicated", Operator: corev1.TolerationOpExists, Value: "system",
			}}),
		)
		_, err := New(WithConfig(cfg))
		if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
			t.Fatalf("New error = %v, want ErrCodeInvalidRequest", err)
		}
		if !strings.Contains(err.Error(), "WithSystemNodeTolerations") {
			t.Errorf("New error does not name the option: %v", err)
		}

		b, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		b.Config = cfg
		_, err = b.collectComponentReadiness(context.Background(), rr, nil, nil)
		if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
			t.Fatalf("collectComponentReadiness error = %v, want ErrCodeInvalidRequest", err)
		}
		if !strings.Contains(err.Error(), "--system-node-toleration") {
			t.Errorf("error does not name the source flag: %v", err)
		}
	})

	t.Run("network-operator readiness gate emitted when NCP manifest is attached", func(t *testing.T) {
		// Guards issue #2251: readiness.yaml for the Helm network-operator
		// must ship in the embedded FS so RDMA recipes get a NIC-stack
		// readiness gate. Uses the pure embedded provider so a rename/move
		// of the on-disk readiness.yaml breaks this test. Attaches the
		// aks.yaml-style NCP manifest under the network-operator ref so the
		// recipeAttachesNicClusterPolicy probe (#2337) returns true and the
		// gate is emitted.
		embeddedOnly := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
		nrr := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{
				Name:      "network-operator",
				Namespace: "nvidia-network-operator",
				ManifestFiles: []string{
					"components/network-operator/manifests/nic-cluster-policy-aks.yaml",
				},
			}},
		}
		nrr.BindDataProvider(embeddedOnly)

		b, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerArgoCD),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), nrr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		manifests, ok := got["network-operator"]
		if !ok {
			t.Fatal("network-operator readiness manifest missing — recipes/components/network-operator/readiness.yaml not shipped?")
		}
		body := string(manifests[readinessManifestKey])
		const ncpRule = `  - apiGroups: ["mellanox.com"]
    resources: ["nicclusterpolicies"]
    verbs: ["get", "list", "watch"]`
		if !strings.Contains(body, ncpRule) {
			t.Errorf("network-operator readiness manifest missing the policy read rule")
		}
		_, configDoc, found := strings.Cut(body, "\nkind: ConfigMap\n")
		if !found {
			t.Fatal("network-operator readiness ConfigMap missing")
		}
		configDoc, _, _ = strings.Cut(configDoc, "\n---\n")
		configDoc = strings.ReplaceAll(configDoc, "{{ .Release.Namespace }}", "nvidia-network-operator")
		var cm corev1.ConfigMap
		if err := yaml.UnmarshalStrict([]byte(configDoc), &cm); err != nil {
			t.Fatal(err)
		}
		test := string(cm.BinaryData["network-operator.yaml"])
		for _, want := range []string{"kind: NicClusterPolicy", "apiVersion: mellanox.com/v1alpha1", "state: ready"} {
			if !strings.Contains(test, want) {
				t.Errorf("network-operator readiness test missing %q:\n%s", want, test)
			}
		}
		// Match-any-by-state design: the assert must NOT pin
		// metadata.name to a specific NCP. Regex targets the pin
		// structure (metadata: followed by an indented name line)
		// so mentions of nic-cluster-policy in the file comments or
		// as manifest paths (recipes/components/.../manifests/
		// nic-cluster-policy-aks.yaml) are not confused with the
		// pin itself.
		pinPattern := regexp.MustCompile(`metadata:\s*\n\s+name:\s+nic-cluster-policy\b`)
		if pinPattern.MatchString(test) {
			t.Errorf("network-operator readiness test must not pin nic-cluster-policy name:\n%s", test)
		}
	})

	// A --data copy of the network-operator entry written before readinessReads
	// existed replaces the embedded entry whole. Its gate keeps the read the
	// component name used to grant, through v1.x, with a deprecation notice.
	t.Run("network-operator entry without readinessReads keeps the read its name granted", func(t *testing.T) {
		provider := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
			recipe.RegistryFileName: []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: network-operator
    displayName: network-operator
    helm:
      defaultRepository: https://helm.ngc.nvidia.com/nvidia
      defaultChart: nvidia/network-operator
      defaultVersion: v26.7.1
`),
		}))
		nrr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
			Name: "network-operator", Namespace: "nvidia-network-operator",
			ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-aks.yaml"},
		}}}
		nrr.BindDataProvider(provider)
		var notices []deprecation.Notice
		previous := warnDeprecated
		warnDeprecated = func(n deprecation.Notice) { notices = append(notices, n) }
		t.Cleanup(func() { warnDeprecated = previous })

		b, err := New(WithConfig(config.NewConfig(config.WithReadinessHooks(true), config.WithDeployer(config.DeployerHelm))))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), nrr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		const ncpRule = `  - apiGroups: ["mellanox.com"]
    resources: ["nicclusterpolicies"]
    verbs: ["get", "list", "watch"]`
		if body := string(got["network-operator"][readinessManifestKey]); !strings.Contains(body, ncpRule) {
			t.Errorf("gate manifest missing the policy read rule:\n%s", body)
		}
		if len(notices) != 1 || notices[0].RemovedIn != "v2.0.0" || !strings.Contains(notices[0].Subject, "readinessReads") {
			t.Errorf("deprecation notices = %+v, want one for the entry without readinessReads", notices)
		}
	})

	t.Run("network-operator gate skipped when no NCP manifest is attached (kind shape)", func(t *testing.T) {
		// Guards issue #2337: recipes like kind and Talos-mixin bases
		// include the network-operator component but attach no NCP CR;
		// the pinned Helm chart does not template one either, so the gate
		// would poll to --max-wait timeout. Emission must be suppressed.
		embeddedOnly := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
		nrr := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{
				Name:      "network-operator",
				Namespace: "nvidia-network-operator",
				// Attach a non-NCP manifest (mirrors os-talos.yaml which
				// attaches only a Namespace) — the probe must not
				// misidentify this as an NCP declaration.
				ManifestFiles: []string{
					"components/network-operator/manifests/talos-namespace.yaml",
				},
			}},
		}
		nrr.BindDataProvider(embeddedOnly)

		b, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerArgoCD),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), nrr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if _, present := got["network-operator"]; present {
			t.Fatal("network-operator readiness gate must be skipped when no NCP is attached; got a gate manifest")
		}
	})

	t.Run("network-operator gate emitted when NCP is attached by a sibling ref", func(t *testing.T) {
		// The NCP is often attached by a different ref than the one
		// whose readiness gate needs it (e.g., a hypothetical overlay
		// splits network-operator across a base ref and an
		// NCP-attaching ref). The probe must see the whole recipe.
		embeddedOnly := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
		nrr := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{Name: "network-operator", Namespace: "nvidia-network-operator"},
				{Name: "sidecar", ManifestFiles: []string{
					"components/network-operator/manifests/nic-cluster-policy-aks.yaml",
				}},
			},
		}
		nrr.BindDataProvider(embeddedOnly)

		b, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerArgoCD),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(context.Background(), nrr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if _, present := got["network-operator"]; !present {
			t.Fatal("network-operator readiness gate missing; probe must scan every ref's manifests, not only the ref being emitted")
		}
	})

	t.Run("registry entry declares the API groups its gate reads", func(t *testing.T) {
		const (
			component = "example-operator"
			readsRule = `  - apiGroups: ["operator.example.com"]
    resources: ["widgets"]
    verbs: ["get", "list", "watch"]
`
		)
		gate := `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: example-operator-readiness
spec:
  steps:
    - try:
        - assert:
            resource:
              apiVersion: operator.example.com/v1
              kind: Widget
              status:
                phase: Ready
`
		registry := func(deploy string) []byte {
			return []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + component + `
    displayName: Example Operator
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/operator
      defaultVersion: v1.0.0
` + deploy)
		}
		collect := func(t *testing.T, deploy string) (map[string]map[string][]byte, error) {
			t.Helper()
			provider := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
				recipe.RegistryFileName:                             registry(deploy),
				"components/" + component + "/" + readinessFileName: []byte(gate),
			}))
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: component, Namespace: "example"}}}
			rr.BindDataProvider(provider)
			b, err := New(WithConfig(config.NewConfig(config.WithReadinessHooks(true), config.WithDeployer(config.DeployerHelm))))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return b.collectComponentReadiness(context.Background(), rr, nil, nil)
		}

		got, err := collect(t, "    deploy:\n      readinessReads:\n        - group: operator.example.com\n          resources: [widgets]\n")
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if body := string(got[component][readinessManifestKey]); !strings.Contains(body, readsRule) {
			t.Errorf("gate manifest missing the declared read rule:\n%s", body)
		}

		_, err = collect(t, "")
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest,
			`reads API group "operator.example.com", which its registry entry does not declare in deploy.readinessReads`)
	})

	t.Run("malformed test rejected", func(t *testing.T) {
		badDir := providertest.WriteDir(t, map[string][]byte{
			recipe.RegistryFileName:                        []byte(providertest.EmptyRegistryYAML),
			"components/gpu-operator/" + readinessFileName: []byte("kind: ConfigMap\n"),
		})
		badLayered := dataDirProvider(t, badDir)
		badRR := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}},
		}
		badRR.BindDataProvider(badLayered)

		b, err := New(WithConfig(config.NewConfig(config.WithReadinessHooks(true))))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := b.collectComponentReadiness(context.Background(), badRR, nil, nil); err == nil {
			t.Fatal("expected error for malformed readiness.yaml")
		}
	})
}

func TestRecipeAttachesNicClusterPolicy(t *testing.T) {
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	tests := []struct {
		name string
		refs []recipe.ComponentRef
		want bool
	}{
		{
			name: "empty refs",
			refs: nil,
			want: false,
		},
		{
			name: "ref with no manifests",
			refs: []recipe.ComponentRef{{Name: "network-operator"}},
			want: false,
		},
		{
			name: "ref attaches non-NCP manifest",
			refs: []recipe.ComponentRef{{
				Name:          "network-operator",
				ManifestFiles: []string{"components/network-operator/manifests/talos-namespace.yaml"},
			}},
			want: false,
		},
		{
			name: "ref attaches NCP via ManifestFiles",
			refs: []recipe.ComponentRef{{
				Name:          "network-operator",
				ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-aks.yaml"},
			}},
			want: true,
		},
		{
			name: "ref attaches NCP via PreManifestFiles",
			refs: []recipe.ComponentRef{{
				Name:             "network-operator",
				PreManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-aks.yaml"},
			}},
			want: true,
		},
		{
			name: "NCP attached by a sibling ref",
			refs: []recipe.ComponentRef{
				{Name: "network-operator"},
				{Name: "sidecar", ManifestFiles: []string{
					"components/network-operator/manifests/nic-cluster-policy-aks.yaml",
				}},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := recipeAttachesNicClusterPolicy(context.Background(), provider, tt.refs, nil)
			if err != nil {
				t.Fatalf("recipeAttachesNicClusterPolicy: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRecipeAttachesNicClusterPolicy_HelmUndeployedFiles pins how an NCP in
// a file Helm renders but never deploys (a partial or NOTES.txt) counts
// (#4256). Without a chart render only a deployed manifest counts. With
// Flux's render a partial's NCP counts when a template that executes includes
// it, and a chart the bundle cannot render counts any NCP in its source.
func TestRecipeAttachesNicClusterPolicy_HelmUndeployedFiles(t *testing.T) {
	const (
		ncp       = "apiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\nmetadata:\n  name: nic-cluster-policy\n"
		ncpDefine = "{{- define \"review.ncp\" }}\n" + ncp + "{{- end }}\n"
		configMap = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n"
	)
	files := map[string]string{
		"m/_ncp.yaml":       ncpDefine,
		"m/_raw-ncp.yaml":   ncp,
		"m/_two.yaml":       ncpDefine + "{{- define \"review.cm\" }}\n" + configMap + "{{- end }}\n",
		"m/_wrapper.yaml":   "{{- define \"review.wrapper\" }}\n{{ include \"review.ncp\" . }}\n{{- end }}\n",
		"m/_broken.yaml":    "{{ define \"review.ncp\" }}\n" + ncp,
		"m/NOTES.txt":       ncp,
		"m/ncp.yaml":        ncp,
		"m/cm.yaml":         configMap,
		"m/include.yaml":    "{{ include \"review.ncp\" . }}\n",
		"m/template.yaml":   "{{- template \"review.ncp\" . }}\n",
		"m/backtick.yaml":   "{{ include `review.ncp` . }}\n",
		"m/variable.yaml":   "{{ $policy := \"review.ncp\" }}{{ include $policy . }}\n",
		"m/disabled.yaml":   configMap + "{{ if false }}{{ template \"review.ncp\" . }}{{ end }}\n",
		"m/comment.yaml":    configMap + "{{/* {{ include \"review.ncp\" . }} */}}\n",
		"m/by-value.yaml":   "{{ if (index .Values \"network-operator\").ncp }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"m/wrapper.yaml":    "{{ include \"review.wrapper\" . | nindent 0 }}\n",
		"m/include-cm.yaml": "{{ include \"review.cm\" . }}\n",
		"m/required.yaml":   "{{ required \"x\" .Values }}\n",
		"m/metadata.yaml": "{{ if and (eq .Chart.Name \"network-operator\") (eq .Chart.Version \"1.2.3\")" +
			" (eq .Release.Namespace \"flux-ns\") }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"n/NOTES.txt":               ncpDefine,
		"n/include.yaml":            "{{ include \"review.ncp\" . }}\n",
		"d/_a.yaml":                 "{{- define \"review.dup\" }}\n" + ncp + "{{- end }}\n",
		"d/_b.yaml":                 "{{- define \"review.dup\" }}\n" + configMap + "{{- end }}\n",
		"d/deep/_dup.yaml":          "{{- define \"review.deep\" }}\n" + ncp + "{{- end }}\n",
		"d/_shallow.yaml":           "{{- define \"review.deep\" }}\n" + configMap + "{{- end }}\n",
		"d/include-dup.yaml":        "{{ include \"review.dup\" . }}\n",
		"d/include-deep.yaml":       "{{ include \"review.deep\" . }}\n",
		"c/_loop.yaml":              "{{- define \"review.loop\" }}{{ include \"review.loop\" . }}{{ end }}\n" + ncpDefine,
		"c/include.yaml":            "{{ include \"review.loop\" . }}\n",
		"q/_quoted.yaml":            "{{- define \"review.quoted\" }}\napiVersion: \"mellanox.com/v1alpha1\"\nkind: \"NicClusterPolicy\"\n{{- end }}\n",
		"q/_flow.yaml":              "{{- define \"review.flow\" }}\n{apiVersion: mellanox.com/v1alpha1, kind: NicClusterPolicy}\n{{- end }}\n",
		"q/quoted.yaml":             "{{ include \"review.quoted\" . }}\n",
		"q/not-yaml.yaml":           "{{ include \"review.ncp\" . }}\n  bad: [\n",
		"o/version.yaml":            "{{ if ne .Chart.Version \"1.2.3\" }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"l/_list.yaml":              "{{- define \"review.list\" }}\napiVersion: v1\nkind: List\nitems:\n- apiVersion: mellanox.com/v1alpha1\n  kind: NicClusterPolicy\n  metadata:\n    name: nic-cluster-policy\n{{- end }}\n",
		"l/_typed.yaml":             "{{- define \"review.typed\" }}\napiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicyList\nitems:\n- metadata:\n    name: nic-cluster-policy\n{{- end }}\n",
		"l/typed.yaml":              "{{ include \"review.typed\" . }}\n",
		"k/_comment.yaml":           "{{- define \"review.comment\" }}\napiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy # network operator\n{{- end }}\n",
		"o/digest.yaml":             "{{ if eq .Chart.Version \"1.2.3+000000000000\" }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"v/_kind.yaml":              "{{- define \"review.kind\" }}\napiVersion: mellanox.com/v1alpha1\nkind: {{ (index .Values \"network-operator\").policyKind }}\n{{- end }}\n",
		"v/kind.yaml":               "{{ include \"review.kind\" . }}\n",
		"v/_dynamic-kind.yaml":      "{{- define \"review.dynkind\" }}\napiVersion: mellanox.com/v1alpha1\nkind: {{ (index .Values \"network-operator\").policy.kind }}\n{{- end }}\n",
		"v/dynamic-kind.yaml":       "{{ include \"review.dynkind\" . }}\n",
		"v/_flow-kind.yaml":         "{{- define \"review.flowkind\" }}\n{apiVersion: mellanox.com/v1alpha1, kind: {{ (index .Values \"network-operator\").policy.kind }}, metadata: {name: ncp}}\n{{- end }}\n",
		"v/flow-kind.yaml":          "{{ include \"review.flowkind\" . }}\n",
		"v/_after-action-kind.yaml": "{{- define \"review.actionkind\" }}\napiVersion: mellanox.com/v1alpha1\n{{- if true }}kind: \"{{ (index .Values \"network-operator\").policy.kind }}\"{{ end }}\n{{- end }}\n",
		"v/after-action-kind.yaml":  "{{ include \"review.actionkind\" . }}\n",
		"v/_subkind.yaml":           "{{- define \"review.subkind\" }}\napiVersion: v1\nkind: ConfigMap\ndata:\n  subkind: {{ (index .Values \"network-operator\").x }}\n{{- end }}\n",
		"v/subkind.yaml":            "{{ include \"review.subkind\" . }}\n",
		"i/by-namespace.yaml":       "{{ if eq .Release.Namespace \"ref-ns\" }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"i/by-pre-chart.yaml":       "{{ if eq .Chart.Name \"network-operator-pre\" }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"i/default-true.yaml":       "{{ if default true (index .Values \"network-operator\").ncp }}{{ include \"review.ncp\" . }}{{ end }}\n",
		"i/_other-group.yaml":       "{{- define \"review.other\" }}\napiVersion: example.com/v1\nkind: NicClusterPolicy\nmetadata:\n  name: ncp\n{{- end }}\n",
		"i/other-group.yaml":        "{{ include \"review.other\" . }}\n",
		"y/_directive.yaml":         "{{- define \"review.directive\" }}\n%YAML 1.1\n---\napiVersion: v1\nkind: ConfigMap\ndata:\n  note: NicClusterPolicy\n{{- end }}\n",
		"y/directive.yaml":          "{{ include \"review.directive\" . }}\n",
		"r/_nested.yaml":            "{{- define \"review.nested\" }}\nkind: List\nitems:\n- kind: List\n  items:\n  - apiVersion: mellanox.com/v1alpha1\n    kind: NicClusterPolicy\n{{- end }}\n",
		"r/nested.yaml":             "{{ include \"review.nested\" . }}\n",
		"r/_no-kind.yaml":           "{{- define \"review.nokind\" }}\nmetadata:\n  name: cm\n{{- end }}\n",
		"r/no-kind.yaml":            "{{ include \"review.nokind\" . }}\n",
		"r/_glued.yaml":             "{{- define \"review.glued\" }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n---apiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\n{{- end }}\n",
		"r/glued.yaml":              "{{ include \"review.glued\" . }}\n",
		"r/_items.yaml":             "{{- define \"review.items\" }}\napiVersion: example.com/v1\nkind: Bundle\nitems:\n- apiVersion: mellanox.com/v1alpha1\n  kind: NicClusterPolicy\n{{- end }}\n",
		"r/items.yaml":              "{{ include \"review.items\" . }}\n",
	}
	data := make(map[string][]byte, len(files))
	for name, content := range files {
		data[name] = []byte(content)
	}
	provider := providertest.NewMap(data)
	tests := []struct {
		name      string
		pre       []string
		main      []string
		namespace string
		values    map[string]any
		dynamic   bool
		oci       bool
		version   string
		want      bool
	}{
		{name: "deployed manifest", main: []string{"m/ncp.yaml"}, want: true},
		{name: "NOTES.txt", main: []string{"m/NOTES.txt"}, want: false},
		{name: "NOTES.txt in pre chart", pre: []string{"m/NOTES.txt"}, want: false},
		{name: "unused partial", main: []string{"m/_ncp.yaml", "m/cm.yaml"}, want: false},
		{name: "unused partial in pre chart", pre: []string{"m/_ncp.yaml"}, want: false},
		{name: "partial outside a define", main: []string{"m/_raw-ncp.yaml", "m/cm.yaml"}, want: false},
		{name: "partial included", main: []string{"m/_ncp.yaml", "m/include.yaml"}, want: true},
		{name: "partial included in pre chart", pre: []string{"m/include.yaml", "m/_ncp.yaml"}, want: true},
		{name: "partial rendered by template", main: []string{"m/_ncp.yaml", "m/template.yaml"}, want: true},
		{name: "partial included by a raw-string name", main: []string{"m/_ncp.yaml", "m/backtick.yaml"}, want: true},
		{name: "partial included by a variable name", main: []string{"m/_ncp.yaml", "m/variable.yaml"}, want: true},
		{name: "partial included in a branch that does not execute", main: []string{"m/_ncp.yaml", "m/disabled.yaml"}, want: false},
		{name: "partial included in a comment", main: []string{"m/_ncp.yaml", "m/comment.yaml"}, want: false},
		{name: "partial included when a value enables it", main: []string{"m/_ncp.yaml", "m/by-value.yaml"}, values: map[string]any{"ncp": true}, want: true},
		{name: "partial not included when a value disables it", main: []string{"m/_ncp.yaml", "m/by-value.yaml"}, values: map[string]any{"ncp": false}, want: false},
		{name: "partial included through another partial", main: []string{"m/_wrapper.yaml", "m/_ncp.yaml", "m/wrapper.yaml"}, want: true},
		{name: "sibling define included", main: []string{"m/_two.yaml", "m/include-cm.yaml"}, want: false},
		{name: "partial included by chart metadata", main: []string{"m/_ncp.yaml", "m/metadata.yaml"}, want: true},
		{name: "define in NOTES.txt included", main: []string{"n/NOTES.txt", "n/include.yaml"}, want: true},
		// Helm parses a directory's files in descending name order and deeper
		// paths first; the define parsed last wins.
		{name: "repeated define resolves by name order", main: []string{"d/_a.yaml", "d/_b.yaml", "d/include-dup.yaml"}, want: true},
		{name: "repeated define resolves by depth", main: []string{"d/deep/_dup.yaml", "d/_shallow.yaml", "d/include-deep.yaml"}, want: false},
		{name: "rendered output that is not YAML is scanned as text", main: []string{"m/_ncp.yaml", "q/not-yaml.yaml"}, want: true},
		{name: "fallback accepts quoted fields", main: []string{"q/_quoted.yaml", "m/required.yaml"}, want: true},
		// A Git source's chart version is known; an OCI source's gains a digest.
		{name: "NCP keyed on a Git chart version", main: []string{"m/_ncp.yaml", "o/version.yaml"}, want: false},
		{name: "NCP keyed on an OCI chart version", main: []string{"m/_ncp.yaml", "o/version.yaml"}, oci: true, want: true},
		{name: "NCP keyed on chart metadata with an OCI source", main: []string{"m/_ncp.yaml", "m/metadata.yaml"}, oci: true, want: true},
		{name: "rendered typed list of NCPs", main: []string{"l/_typed.yaml", "l/typed.yaml"}, want: true},
		{name: "fallback accepts a trailing comment", main: []string{"k/_comment.yaml", "m/required.yaml"}, want: true},
		{name: "fallback for install-time values accepts quoted fields", main: []string{"q/_quoted.yaml", "q/quoted.yaml"}, dynamic: true, want: true},
		{name: "OCI digest replaces build metadata", main: []string{"m/_ncp.yaml", "o/digest.yaml"}, oci: true, version: "1.2.3+build.5", want: true},
		{name: "fallback counts a List of an NCP", main: []string{"l/_list.yaml", "m/required.yaml"}, want: true},
		{name: "fallback counts a flow-style NCP", main: []string{"q/_flow.yaml", "m/required.yaml"}, want: true},
		{name: "fallback for install-time values counts a typed list", main: []string{"l/_typed.yaml", "l/typed.yaml"}, dynamic: true, want: true},
		{name: "kind from a value", main: []string{"v/_kind.yaml", "v/kind.yaml"}, values: map[string]any{"policyKind": "NicClusterPolicy"}, want: true},
		{name: "fallback counts a kind from a value", main: []string{"v/_kind.yaml", "m/required.yaml"}, values: map[string]any{"policyKind": "NicClusterPolicy"}, want: true},
		{name: "fallback for install-time values counts a kind from a value", main: []string{"v/_kind.yaml", "v/kind.yaml"}, values: map[string]any{"policyKind": "NicClusterPolicy"}, dynamic: true, want: true},
		{name: "kind in values but the include does not execute", main: []string{"m/_ncp.yaml", "m/disabled.yaml"}, values: map[string]any{"policyKind": "NicClusterPolicy"}, want: false},
		{name: "kind in values but the partial is unused", main: []string{"m/_ncp.yaml", "m/cm.yaml"}, values: map[string]any{"policyKind": "NicClusterPolicy"}, want: false},
		{name: "chart of only a partial with install-time values", main: []string{"m/_ncp.yaml"}, dynamic: true, want: false},
		{name: "chart of only partials that do not render", main: []string{"m/_ncp.yaml", "m/_broken.yaml"}, want: false},
		{name: "chart of a partial and notes", main: []string{"m/_ncp.yaml", "m/NOTES.txt"}, dynamic: true, want: false},
		{name: "fallback counts a kind set only at install time", main: []string{"v/_dynamic-kind.yaml", "v/dynamic-kind.yaml"}, dynamic: true, want: true},
		{name: "fallback counts a flow-style kind set only at install time", main: []string{"v/_flow-kind.yaml", "v/flow-kind.yaml"}, dynamic: true, want: true},
		{name: "fallback counts a quoted kind after a template action", main: []string{"v/_after-action-kind.yaml", "v/after-action-kind.yaml"}, dynamic: true, want: true},
		{name: "fallback ignores another key ending in kind", main: []string{"v/_subkind.yaml", "v/subkind.yaml"}, dynamic: true, want: false},
		{name: "fallback without an NCP stays silent", main: []string{"m/cm.yaml", "m/required.yaml"}, want: false},
		{name: "include cycle counts its source", main: []string{"c/_loop.yaml", "c/include.yaml"}, want: true},
		// The main chart cannot render an include of a define it lacks.
		{name: "include of a partial in the other chart", pre: []string{"m/_ncp.yaml"}, main: []string{"m/include.yaml"}, want: false},
		{name: "chart that does not parse counts its source", main: []string{"m/_broken.yaml", "m/include.yaml"}, want: true},
		{name: "chart with a function the render lacks counts its source", main: []string{"m/_ncp.yaml", "m/required.yaml"}, want: true},
		{name: "chart with install-time values counts its source", main: []string{"m/_ncp.yaml", "m/disabled.yaml"}, dynamic: true, want: true},
		// Inputs the render copies from Flux's generator.
		{name: "component namespace over the Flux namespace", main: []string{"m/_ncp.yaml", "i/by-namespace.yaml"}, namespace: "ref-ns", want: true},
		{name: "Flux namespace for a component without one", main: []string{"m/_ncp.yaml", "i/by-namespace.yaml"}, want: false},
		{name: "pre chart named as Flux names it", pre: []string{"m/_ncp.yaml", "i/by-pre-chart.yaml"}, want: true},
		{name: "main chart named as Flux names it", main: []string{"m/_ncp.yaml", "i/by-pre-chart.yaml"}, want: false},
		{name: "Sprig default treats false as empty", main: []string{"m/_ncp.yaml", "i/default-true.yaml"}, values: map[string]any{"ncp": false}, want: true},
		{name: "NicClusterPolicy kind in another API group", main: []string{"i/_other-group.yaml", "i/other-group.yaml"}, want: false},
		{name: "rendered %YAML stream that only mentions an NCP", main: []string{"y/_directive.yaml", "y/directive.yaml"}, want: false},
		{name: "rendered list in a list that holds an NCP is scanned as text", main: []string{"r/_nested.yaml", "r/nested.yaml"}, want: true},
		{name: "rendered document naming no kind and no NCP is scanned as text", main: []string{"r/_no-kind.yaml", "r/no-kind.yaml"}, want: false},
		{name: "rendered NCP after text glued to a marker is scanned as text", main: []string{"r/_glued.yaml", "r/glued.yaml"}, want: true},
		{name: "rendered NCP in the items of a kind with no List suffix", main: []string{"r/_items.yaml", "r/items.yaml"}, want: true},
		// Flux writes ./d/_a.yaml as d/_a.yaml, which Helm parses before
		// d/_b.yaml: the define in d/_a.yaml wins, as it does unprefixed.
		{name: "repeated define in a ./-prefixed path", main: []string{"./d/_a.yaml", "d/_b.yaml", "d/include-dup.yaml"}, want: true},
	}
	for _, tt := range tests {
		refs := []recipe.ComponentRef{{Name: networkOperatorComponentName, Namespace: tt.namespace, PreManifestFiles: tt.pre, ManifestFiles: tt.main}}
		render := &ncpChartRender{
			values:       map[string]map[string]any{networkOperatorComponentName: tt.values},
			namespace:    "flux-ns",
			chartVersion: cmp.Or(tt.version, "1.2.3"),
			oci:          tt.oci,
		}
		if tt.dynamic {
			render.dynamic = map[string][]string{networkOperatorComponentName: {"ncp"}}
		}
		t.Run(tt.name+"/flux render", func(t *testing.T) {
			got, err := recipeAttachesNicClusterPolicy(context.Background(), provider, refs, render)
			if err != nil {
				t.Fatalf("recipeAttachesNicClusterPolicy: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
		// Without a render no partial counts: only a deployed NCP does.
		t.Run(tt.name+"/no render", func(t *testing.T) {
			got, err := recipeAttachesNicClusterPolicy(context.Background(), provider, refs, nil)
			if err != nil {
				t.Fatalf("recipeAttachesNicClusterPolicy: %v", err)
			}
			if want := tt.name == "deployed manifest"; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

func TestRequiredPeermemReadinessComponents(t *testing.T) {
	tests := []struct {
		name            string
		criteria        recipe.Criteria
		profile         string
		removeComponent string
		wantRequired    string
	}{
		{
			name: "AKS operator-managed peermem requires the NCP gate",
			criteria: recipe.Criteria{
				Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100,
				Intent: recipe.CriteriaIntentTraining,
			},
			profile:      "gpuStack=operator-managed",
			wantRequired: networkOperatorComponentName,
		},
		{
			name: "AKS azure-managed driver is unaffected",
			criteria: recipe.Criteria{
				Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100,
				Intent: recipe.CriteriaIntentTraining,
			},
			profile: "gpuStack=azure-managed",
		},
		{
			name: "OCP peermem requires the NCP gate",
			criteria: recipe.Criteria{
				Service: recipe.CriteriaServiceOCP,
				Intent:  recipe.CriteriaIntentTraining,
			},
			wantRequired: networkOperatorOCPComponentName,
		},
		{
			name: "DMA-BUF EKS recipe is unaffected",
			criteria: recipe.Criteria{
				Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100,
				OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
			},
		},
		{
			name: "subset without Network Operator is externally satisfied",
			criteria: recipe.Criteria{
				Service: recipe.CriteriaServiceOCP,
				Intent:  recipe.CriteriaIntentTraining,
			},
			removeComponent: networkOperatorOCPComponentName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			criteria := tt.criteria
			result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(
				t.Context(), &criteria, tt.profile)
			if err != nil {
				t.Fatalf("BuildFromCriteriaWithProfile() error = %v", err)
			}

			b, err := New(WithConfig(config.NewConfig()))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			values, err := b.extractComponentValues(t.Context(), result)
			if err != nil {
				t.Fatalf("extractComponentValues() error = %v", err)
			}
			delete(values, tt.removeComponent)

			got, err := b.requiredPeermemReadinessComponents(t.Context(), result, values, nil)
			if err != nil {
				t.Fatalf("requiredPeermemReadinessComponents() error = %v", err)
			}
			if tt.wantRequired == "" {
				if len(got) != 0 {
					t.Fatalf("required = %v, want none", got)
				}
				return
			}
			if _, ok := got[tt.wantRequired]; !ok || len(got) != 1 {
				t.Fatalf("required = %v, want only %s", got, tt.wantRequired)
			}
		})
	}
}

func TestMakePeermemRecipeWithoutReadinessHooksEmitsRequiredGate(t *testing.T) {
	criteria := &recipe.Criteria{
		Service: recipe.CriteriaServiceOCP,
		Intent:  recipe.CriteriaIntentInference,
	}
	resolved, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	b, err := New(WithConfig(config.NewConfig(config.WithVersion("v-test"))))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	outDir := t.TempDir()
	output, err := b.Make(t.Context(), resolved, outDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}
	if output.Deployment == nil {
		t.Fatal("Make() returned nil deployment info")
	}

	joined := strings.Join(output.Deployment.Notes, "\n")
	if strings.Contains(joined, "PEERMEM_READINESS_GATE_DISABLED") || strings.Contains(joined, "readiness gating is disabled") {
		t.Errorf("deployment notes still warn that the peermem gate is disabled: %s", joined)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var networkSeq, gateSeq, gpuSeq string
	var otherGates []string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasSuffix(name, "-network-operator-ocp") && !strings.HasSuffix(name, "-readiness"):
			networkSeq = name
		case strings.HasSuffix(name, "-network-operator-ocp-readiness"):
			gateSeq = name
		case strings.HasSuffix(name, "-gpu-operator-ocp") && !strings.Contains(name, "olm"):
			gpuSeq = name
		case strings.HasSuffix(name, "-readiness") && !strings.Contains(name, "network-operator-ocp"):
			otherGates = append(otherGates, name)
		}
	}
	if networkSeq == "" || gateSeq == "" || gpuSeq == "" {
		t.Fatalf("missing peermem barrier folders: network=%q gate=%q gpu=%q", networkSeq, gateSeq, gpuSeq)
	}
	if networkSeq >= gateSeq || gateSeq >= gpuSeq {
		t.Errorf("folder order network=%s gate=%s gpu=%s, want network < gate < gpu", networkSeq, gateSeq, gpuSeq)
	}
	if len(otherGates) != 0 {
		t.Errorf("emitted non-required readiness gates without --readiness-hooks: %v", otherGates)
	}
}

func TestMakePeermemRequiredGateAcrossDeployers(t *testing.T) {
	resolved, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &recipe.Criteria{
		Service: recipe.CriteriaServiceOCP,
		Intent:  recipe.CriteriaIntentInference,
	})
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}

	for _, deployer := range []config.DeployerType{
		config.DeployerFlux, config.DeployerHelmfile, config.DeployerFleet,
	} {
		t.Run(string(deployer), func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(
				config.WithVersion("v-test"),
				config.WithDeployer(deployer),
			)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			outDir := t.TempDir()
			if _, makeErr := b.Make(t.Context(), resolved, outDir); makeErr != nil {
				t.Fatalf("Make() error = %v", makeErr)
			}
			found := false
			err = filepathWalkHasReadiness(outDir, "network-operator-ocp-readiness", &found)
			if err != nil {
				t.Fatalf("walk: %v", err)
			}
			if !found {
				t.Fatal("required NicClusterPolicy gate was not emitted")
			}
		})
	}

	t.Run("fleet-helmop", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(
			config.WithVersion("v-test"),
			config.WithDeployer(config.DeployerFleet),
			config.WithFleetMode(config.FleetModeHelmOp),
		)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		_, err = b.Make(t.Context(), resolved, t.TempDir())
		if err == nil {
			t.Fatal("expected Fleet HelmOp to reject the peermem readiness gate")
		}
		if !strings.Contains(err.Error(), "helmop") {
			t.Errorf("error = %v, want helmop rejection", err)
		}
	})
}

func TestRequiredPeermemGateFollowsSetOverride(t *testing.T) {
	resolved, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &recipe.Criteria{
		Service: recipe.CriteriaServiceOCP,
		Intent:  recipe.CriteriaIntentTraining,
	})
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	b, err := New(WithConfig(config.NewConfig(
		config.WithVersion("v-test"),
		config.WithValueOverrides(map[string]map[string]string{
			"gpuoperatorocp": {"driver.rdma.enabled": "false"},
		}),
	)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	values, err := b.extractComponentValues(t.Context(), resolved)
	if err != nil {
		t.Fatalf("extractComponentValues() error = %v", err)
	}
	got, err := b.requiredPeermemReadinessComponents(t.Context(), resolved, values, nil)
	if err != nil {
		t.Fatalf("requiredPeermemReadinessComponents() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("required = %v, want none after --set driver.rdma.enabled=false", got)
	}
}

func filepathWalkHasReadiness(root, needle string, found *bool) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(path, needle) {
			*found = true
		}
		return nil
	})
}

// TestRecipeAttachesNicClusterPolicy_CanceledContext confirms an already-
// canceled ctx is surfaced as ErrCodeCanceled through wrapCtxErr rather
// than swallowed into a false-negative "no NCP" answer that would silently
// suppress the readiness gate for a real RDMA recipe.
func TestRecipeAttachesNicClusterPolicy_CanceledContext(t *testing.T) {
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	refs := []recipe.ComponentRef{{
		Name:          "network-operator",
		ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-aks.yaml"},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got, err := recipeAttachesNicClusterPolicy(ctx, provider, refs, nil)
	if err == nil {
		t.Fatalf("want cancellation error; got present=%v err=nil", got)
	}
	if got {
		t.Fatalf("cancellation must not report present=true; got present=%v", got)
	}
	if !stderrors.Is(err, context.Canceled) {
		t.Fatalf("want errors.Is(err, context.Canceled); got %v", err)
	}
	var se *aicrerrors.StructuredError
	if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeCanceled {
		t.Fatalf("want ErrCodeCanceled; got %v", err)
	}
}

// TestRenderedDeclaresNicClusterPolicy_CanceledContext checks that a ctx that
// has ended is reported, not read as an answer.
func TestRenderedDeclaresNicClusterPolicy_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := renderedDeclaresNicClusterPolicy(ctx, "ncp.yaml",
		[]byte("apiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\n"))
	if got {
		t.Errorf("present = true after cancellation, want false")
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
}

// TestRecipeAttachesNicClusterPolicy_ReadError confirms a missing manifest
// path surfaces a wrapped read error carrying ErrCodeNotFound (propagated
// via PropagateOrWrap) rather than degrading to (false, nil) — the latter
// would silently skip the readiness gate on a real RDMA recipe when the
// probe hits transient FS trouble.
func TestRecipeAttachesNicClusterPolicy_ReadError(t *testing.T) {
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	refs := []recipe.ComponentRef{{
		Name:          "network-operator",
		ManifestFiles: []string{"components/network-operator/manifests/does-not-exist.yaml"},
	}}

	got, err := recipeAttachesNicClusterPolicy(context.Background(), provider, refs, nil)
	if err == nil {
		t.Fatalf("want read error; got present=%v err=nil", got)
	}
	if got {
		t.Fatalf("read error must not report present=true; got present=%v", got)
	}
	var se *aicrerrors.StructuredError
	if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeNotFound {
		t.Fatalf("want ErrCodeNotFound (propagated from GetManifestContentWithContext); got %v", err)
	}
}

// TestNCPRegexNearMiss pins ncpKindRE and ncpAPIVersionRE against the
// near-miss shapes their comments claim to reject: commented lines, indented
// lines, and single-signal (kind-only or apiVersion-only) documents. Also
// pins the forward-compatibility claim that a v1beta1 apiVersion still
// matches when paired with the kind. A future edit that drops (?m), the ^
// anchor, or the AND between the two patterns would silently re-introduce
// the #2337 false-emit regression; this test fails it instead.
func TestNCPRegexNearMiss(t *testing.T) {
	// AND semantics used by recipeAttachesNicClusterPolicy — encode it here
	// so a same-doc match is what the assertion actually pins.
	matches := func(doc string) bool {
		return ncpKindRE.MatchString(doc) && ncpAPIVersionRE.MatchString(doc)
	}
	tests := []struct {
		name string
		doc  string
		want bool
	}{
		{
			name: "commented kind + apiVersion is not a match",
			doc:  "# kind: NicClusterPolicy\n# apiVersion: mellanox.com/v1alpha1\n",
			want: false,
		},
		{
			name: "indented kind + apiVersion is not a match (list item shape)",
			doc:  "items:\n  - kind: NicClusterPolicy\n    apiVersion: mellanox.com/v1alpha1\n",
			want: false,
		},
		{
			name: "apiVersion alone is not a match",
			doc:  "apiVersion: mellanox.com/v1alpha1\nkind: Something\n",
			want: false,
		},
		{
			name: "kind alone is not a match",
			doc:  "apiVersion: v1\nkind: NicClusterPolicy\n",
			want: false,
		},
		{
			name: "kind + v1alpha1 apiVersion is a match",
			doc:  "apiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\n",
			want: true,
		},
		{
			name: "kind + v1beta1 apiVersion is a match (forward-compat)",
			doc:  "apiVersion: mellanox.com/v1beta1\nkind: NicClusterPolicy\n",
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matches(tt.doc); got != tt.want {
				t.Errorf("matches(%q) = %v, want %v", tt.doc, got, tt.want)
			}
		})
	}
}

func TestWrapCtxErr(t *testing.T) {
	// Pins the invariants required by the review: the returned error must
	// (a) carry the distinguished ErrCode — ErrCodeCanceled for explicit
	// cancellation, ErrCodeTimeout for deadline expiration — (b) preserve
	// the underlying context sentinel through Unwrap so callers can branch
	// on stderrors.Is, and (c) surface a message that distinguishes the
	// two exit paths.
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := wrapCtxErr(ctx, "unit test")
		if !stderrors.Is(err, context.Canceled) {
			t.Fatalf("want errors.Is(err, context.Canceled); got %v", err)
		}
		if stderrors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("must not conflate cancellation with deadline; got %v", err)
		}
		var se *aicrerrors.StructuredError
		if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeCanceled {
			t.Fatalf("want ErrCodeCanceled; got %v", err)
		}
		if !strings.Contains(err.Error(), "cancelled") {
			t.Errorf("message should distinguish cancellation; got %q", err.Error())
		}
	})
	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
		defer cancel()
		<-ctx.Done() // ensure ctx.Err() has flipped to DeadlineExceeded before the call
		err := wrapCtxErr(ctx, "unit test")
		if !stderrors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want errors.Is(err, context.DeadlineExceeded); got %v", err)
		}
		if stderrors.Is(err, context.Canceled) {
			t.Fatalf("must not conflate deadline with cancellation; got %v", err)
		}
		var se *aicrerrors.StructuredError
		if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeTimeout {
			t.Fatalf("want ErrCodeTimeout; got %v", err)
		}
		if !strings.Contains(err.Error(), "deadline exceeded") {
			t.Errorf("message should distinguish deadline; got %q", err.Error())
		}
	})
}

func TestBuildDeployer_ReadinessHooksUnsupportedDeployer(t *testing.T) {
	b, err := New(WithConfig(config.NewConfig(
		config.WithReadinessHooks(true),
		config.WithDeployer(config.DeployerFlux),
	)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}}}
	_, err = b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
	if err == nil {
		t.Fatal("expected error for flux + readiness-hooks")
	}
	var se *aicrerrors.StructuredError
	if !stderrors.As(err, &se) || se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Fatalf("want ErrCodeInvalidRequest, got %v", err)
	}
}

// TestIncludedPartialNicClusterPolicyByDeployer pins which decisions follow
// an include into a partial (#4256). Only Flux hands the partial to Helm, so
// only Flux treats that NCP as requiring the NicClusterPolicy gate.
func TestIncludedPartialNicClusterPolicyByDeployer(t *testing.T) {
	const ncpDefine = "{{- define \"review.ncp\" }}\napiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\nmetadata:\n  name: nic-cluster-policy\n{{- end }}\n"
	provider := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:              []byte(providertest.EmptyRegistryYAML),
		"components/review/_ncp.yaml":        []byte(ncpDefine),
		"components/review/include-ncp.yaml": []byte("{{ include \"review.ncp\" . }}\n"),
	}))
	rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
		{Name: gpuOperatorComponentName},
		{Name: networkOperatorComponentName, Namespace: "nvidia-network-operator", ManifestFiles: []string{
			"components/review/_ncp.yaml", "components/review/include-ncp.yaml",
		}},
	}}
	rr.BindDataProvider(provider)

	t.Run("readiness gate", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(
			config.WithReadinessHooks(true),
			config.WithDeployer(config.DeployerArgoCD),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(t.Context(), rr, nil, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if _, present := got[networkOperatorComponentName]; present {
			t.Error("network-operator gate emitted for an NCP only a partial defines")
		}
	})

	values := map[string]map[string]any{
		gpuOperatorComponentName:     {"driver": map[string]any{"enabled": true, "rdma": map[string]any{"enabled": true}}},
		networkOperatorComponentName: {},
	}
	t.Run("flux readiness gate follows a partial NCP", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(
			config.WithDeployer(config.DeployerFlux),
			config.WithVersion("v-test"),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got, err := b.collectComponentReadiness(t.Context(), rr, values, nil)
		if err != nil {
			t.Fatalf("collectComponentReadiness: %v", err)
		}
		if _, present := got[networkOperatorComponentName]; !present {
			t.Fatal("Flux must emit the required network-operator gate when a deployed partial includes the NicClusterPolicy")
		}
	})
	for _, tt := range []struct {
		deployer config.DeployerType
		want     bool
	}{
		{config.DeployerFlux, true},
		{config.DeployerHelm, false},
	} {
		t.Run("peermem required/"+string(tt.deployer), func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(config.WithDeployer(tt.deployer))))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			got, err := b.requiredPeermemReadinessComponents(t.Context(), rr, values, nil)
			if err != nil {
				t.Fatalf("requiredPeermemReadinessComponents: %v", err)
			}
			_, present := got[networkOperatorComponentName]
			if present != tt.want {
				t.Errorf("required = %v, want required=%v", got, tt.want)
			}
		})
	}
}

// TestFluxPeermemRequiredRenderInputs pins the inputs the Flux peermem gate
// derives from the bundle config: the release namespace for a ref without
// one, the normalized chart version, and the digest-shaped chart version an
// OCI source reconciles with.
func TestFluxPeermemRequiredRenderInputs(t *testing.T) {
	const ncpDefine = "{{- define \"review.ncp\" }}\napiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\nmetadata:\n  name: nic-cluster-policy\n{{- end }}\n"
	provider := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:               []byte(providertest.EmptyRegistryYAML),
		"components/review/_ncp.yaml":         []byte(ncpDefine),
		"components/review/by-namespace.yaml": []byte("{{ if eq .Release.Namespace \"flux-ns\" }}{{ include \"review.ncp\" . }}{{ end }}\n"),
		"components/review/by-digest.yaml":    []byte("{{ if eq .Chart.Version \"1.2.3+000000000000\" }}{{ include \"review.ncp\" . }}{{ end }}\n"),
		"components/review/by-version.yaml":   []byte("{{ if eq .Chart.Version \"1.2.3\" }}{{ include \"review.ncp\" . }}{{ end }}\n"),
	}))
	values := map[string]map[string]any{
		gpuOperatorComponentName:     {"driver": map[string]any{"enabled": true, "rdma": map[string]any{"enabled": true}}},
		networkOperatorComponentName: {},
	}
	tests := []struct {
		name     string
		manifest string
		opts     []config.Option
		want     bool
	}{
		{"Flux namespace for a ref without one", "by-namespace.yaml", []config.Option{config.WithFluxNamespace("flux-ns")}, true},
		{"other Flux namespace", "by-namespace.yaml", []config.Option{config.WithFluxNamespace("other")}, false},
		{"OCI source digest", "by-digest.yaml", []config.Option{config.WithVersion("1.2.3+build.5"), config.WithOCISourceName("aicr")}, true},
		{"Git source has no digest", "by-digest.yaml", []config.Option{config.WithVersion("1.2.3+build.5")}, false},
		{"v-prefixed version normalized", "by-version.yaml", []config.Option{config.WithVersion("v1.2.3")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				{Name: gpuOperatorComponentName},
				{Name: networkOperatorComponentName, ManifestFiles: []string{
					"components/review/_ncp.yaml", "components/review/" + tt.manifest,
				}},
			}}
			rr.BindDataProvider(provider)
			b, err := New(WithConfig(config.NewConfig(append(tt.opts, config.WithDeployer(config.DeployerFlux))...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			got, err := b.requiredPeermemReadinessComponents(t.Context(), rr, values, nil)
			if err != nil {
				t.Fatalf("requiredPeermemReadinessComponents: %v", err)
			}
			_, present := got[networkOperatorComponentName]
			if present != tt.want {
				t.Errorf("required = %v, want required=%v", got, tt.want)
			}
		})
	}
}

// TestMakeFluxPeermemGateWithDynamicValues pins that Make hands the
// bundle's dynamic values to the Flux peermem gate: a value set at install
// time leaves the include undecided, so the required gate counts the NCP its
// partial defines.
func TestMakeFluxPeermemGateWithDynamicValues(t *testing.T) {
	const ncpDefine = "{{- define \"review.ncp\" }}\napiVersion: mellanox.com/v1alpha1\nkind: NicClusterPolicy\nmetadata:\n  name: nic-cluster-policy\n{{- end }}\n"
	provider := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:           []byte(providertest.EmptyRegistryYAML),
		"components/review/_ncp.yaml":     []byte(ncpDefine),
		"components/review/disabled.yaml": []byte("{{ if false }}{{ include \"review.ncp\" . }}{{ end }}\n"),
	}))
	for _, tt := range []struct {
		name    string
		dynamic map[string][]string
		want    bool
	}{
		{"without dynamic values", nil, false},
		{"with a dynamic value", map[string][]string{"network-operator-ocp": {"review.flag"}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &recipe.Criteria{
				Service: recipe.CriteriaServiceOCP,
				Intent:  recipe.CriteriaIntentInference,
			})
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			found := false
			for i := range resolved.ComponentRefs {
				if resolved.ComponentRefs[i].Name == "network-operator-ocp" {
					resolved.ComponentRefs[i].PreManifestFiles = nil
					resolved.ComponentRefs[i].ManifestFiles = []string{"components/review/_ncp.yaml", "components/review/disabled.yaml"}
					found = true
				}
			}
			if !found {
				t.Fatal("recipe has no network-operator-ocp")
			}
			resolved.BindDataProvider(provider)
			opts := []config.Option{config.WithVersion("v1.2.3"), config.WithDeployer(config.DeployerFlux)}
			if tt.dynamic != nil {
				opts = append(opts, config.WithDynamicValues(tt.dynamic))
			}
			b, err := New(WithConfig(config.NewConfig(opts...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			outDir := t.TempDir()
			if _, makeErr := b.Make(t.Context(), resolved, outDir); makeErr != nil {
				t.Fatalf("Make: %v", makeErr)
			}
			entries, err := os.ReadDir(outDir)
			if err != nil {
				t.Fatalf("ReadDir: %v", err)
			}
			got := false
			for _, entry := range entries {
				if strings.Contains(entry.Name(), "network-operator-ocp-readiness") {
					got = true
					break
				}
			}
			if got != tt.want {
				t.Errorf("peermem gate emitted = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRecipeAttachesNicClusterPolicy_StopsAtFirstMatch pins that without a
// chart render the probe stops at the first manifest that declares an NCP,
// so a later unreadable path does not fail it.
func TestRecipeAttachesNicClusterPolicy_StopsAtFirstMatch(t *testing.T) {
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	refs := []recipe.ComponentRef{{Name: networkOperatorComponentName, ManifestFiles: []string{
		"components/network-operator/manifests/nic-cluster-policy-aks.yaml",
		"components/network-operator/manifests/does-not-exist.yaml",
	}}}
	got, err := recipeAttachesNicClusterPolicy(context.Background(), provider, refs, nil)
	if err != nil || !got {
		t.Fatalf("recipeAttachesNicClusterPolicy = %v, %v; want true, nil", got, err)
	}
}

// TestLegacyReadinessReadsDeclaredByEmbeddedRegistry keeps the name-based
// fallback a fallback: every component it covers declares the same read in the
// embedded registry, so a stock bundle never relies on the name.
func TestLegacyReadinessReadsDeclaredByEmbeddedRegistry(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("load embedded registry: %v", err)
	}
	for name, legacy := range legacyReadinessReads {
		comp := registry.Get(name)
		if comp == nil {
			t.Errorf("%s is not in the embedded registry", name)
			continue
		}
		want := []recipe.ReadinessRead{{Group: legacy.Group, Resources: legacy.Resources}}
		if !reflect.DeepEqual(comp.Deploy.ReadinessReads, want) {
			t.Errorf("%s deploy.readinessReads = %+v, want %+v", name, comp.Deploy.ReadinessReads, want)
		}
	}
}
