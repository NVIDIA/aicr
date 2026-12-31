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
	stderrors "errors"
	"slices"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
)

const (
	wantNFDNICErrorA = "network-operator is in this bundle, but nfd has no nfd-worker rule labelling " +
		"feature.node.kubernetes.io/pci-15b3.present (worker.config.sources.custom), and " +
		"network-operator's chart NodeFeatureRule cannot produce that label " +
		"(nfd.deployNodeFeatureRules is false, or nfd strips pci.device in " +
		"worker.config.core.noPublishFeatures). After nfd-worker restarts nothing labels the NVIDIA " +
		"NIC nodes, and the pods that select on that label (the NicClusterPolicy operands) leave them. " +
		"Select components/nfd/values-nvidia-nics.yaml (values-nvidia-nics-aks.yaml on AKS) as the nfd " +
		"valuesFile in the overlay that adds network-operator, or include its rule in a " +
		"worker.config.sources.custom override. Publishing pci.device again by removing it from " +
		"worker.config.core.noPublishFeatures also needs network-operator nfd.deployNodeFeatureRules: true; " +
		"on AKS use the worker rule instead, because the chart rule also labels the Ethernet VFs."
	wantNFDNICWarningA = "Warning: " + wantNFDNICErrorA + " This is a warning, not an error, because " +
		"nfd sets worker.extraArgs, worker.config.sources.pci, a labelsTemplate rule or a --dynamic label " +
		"input, or network-operator nfd.deployNodeFeatureRules cannot be evaluated, which this check does not evaluate."
	wantNFDNICWarningB = "Warning: nfd labels NVIDIA NIC nodes feature.node.kubernetes.io/pci-15b3.present " +
		"(worker.config.sources.custom), but network-operator is not in this bundle. The GPU Operator " +
		"validator waits on those nodes for the network-operator MOFED driver when the GPU Operator " +
		"manages the driver: driver.enabled=true, driver.rdma.enabled=true and " +
		"driver.rdma.useHostMofed=false. Unless network-operator is " +
		"installed outside this bundle, drop the rule with --set-json " +
		"'nfd:worker.config.sources.custom=[]', which removes every nfd-worker custom rule."
)

var (
	nfdNICTestEKS = recipe.Criteria{
		Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	}
	nfdNICTestAKS = recipe.Criteria{
		Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	}
	nfdNICTestGeneric = recipe.Criteria{
		Service: recipe.CriteriaServiceGeneric, Accelerator: recipe.CriteriaAcceleratorGB300,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	}
)

func TestCheckNFDNICLabelMismatch(t *testing.T) {
	addNetOp := func(values map[string]map[string]any) {
		values[networkOperatorComponentName] = map[string]any{
			"nfd": map[string]any{"deployNodeFeatureRules": false},
		}
	}
	addNetOpWithoutChartRuleKey := func(values map[string]map[string]any) {
		values[networkOperatorComponentName] = map[string]any{
			"nfd": map[string]any{},
		}
	}
	setNFD := func(path string, value any) func(map[string]map[string]any) {
		return func(values map[string]map[string]any) {
			component.SetValueByPath(values["nfd"], path, value)
		}
	}
	setNetOp := func(path string, value any) func(map[string]map[string]any) {
		return func(values map[string]map[string]any) {
			component.SetValueByPath(values[networkOperatorComponentName], path, value)
		}
	}
	dropNetOp := func(values map[string]map[string]any) {
		delete(values, networkOperatorComponentName)
	}

	tests := []struct {
		name         string
		criteria     recipe.Criteria
		mutate       []func(map[string]map[string]any)
		bundlers     []string
		dynamic      []string
		netOpDynamic []string
		want         string
		wantErr      string
	}{
		{
			name:     "eks without network-operator",
			criteria: nfdNICTestEKS,
		},
		{
			name:     "aks network-operator with the aks rule",
			criteria: nfdNICTestAKS,
		},
		{
			name:     "generic network-operator with the generic rule",
			criteria: nfdNICTestGeneric,
		},
		{
			name:     "A: network-operator added on base nfd values",
			criteria: nfdNICTestEKS,
			mutate:   []func(map[string]map[string]any){addNetOp},
			wantErr:  wantNFDNICErrorA,
		},
		{
			name:     "A: exact pci.device strip",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"pci.device"})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A: wildcard strip",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"*"})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A warns: --dynamic sources.custom",
			criteria: nfdNICTestEKS,
			mutate:   []func(map[string]map[string]any){addNetOp},
			dynamic:  []string{"worker.config.sources.custom"},
			want:     wantNFDNICWarningA,
		},
		{
			name:     "A warns: --dynamic parent of noPublishFeatures",
			criteria: nfdNICTestEKS,
			mutate:   []func(map[string]map[string]any){addNetOp},
			dynamic:  []string{"worker.config"},
			want:     wantNFDNICWarningA,
		},
		{
			name:     "A errors: --dynamic outside the label inputs",
			criteria: nfdNICTestEKS,
			mutate:   []func(map[string]map[string]any){addNetOp},
			dynamic:  []string{"worker.config.sources.cpu"},
			wantErr:  wantNFDNICErrorA,
		},
		{
			name:     "A warns: worker.extraArgs set",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.extraArgs", []any{`-options={"core":{"noPublishFeatures":[]}}`})},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A warns: labelsTemplate rule",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.sources.custom", []any{
					map[string]any{
						"name":           "templated",
						"labelsTemplate": "{{ range .pci.device }}pci-{{ .vendor }}.present=true\n{{ end }}",
					},
				})},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A warns: pci source labels by vendor",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.sources.pci", map[string]any{
					"deviceClassWhitelist": []any{"02", "03", "0200", "0207", "12"},
					"deviceLabelFields":    []any{"vendor"},
				})},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A errors: empty pci source",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.sources.pci", map[string]any{})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A warns: typed []string worker.extraArgs",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.extraArgs", []string{`-options={"core":{"noPublishFeatures":[]}}`})},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A silent: typed []map sources.custom rule",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.sources.custom", []map[string]any{{
					"name":   "my-nics",
					"labels": map[string]string{"pci-15b3.present": "true"},
				}})},
		},
		{
			name:     "A errors: empty worker.extraArgs",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.extraArgs", []any{})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A errors: pci republished while chart rule is off",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A errors: generic drops worker rule and republishes pci",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){
				setNFD("worker.config.sources.custom", []any{}),
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
			},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A silent: pci republished and chart rule on",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
				setNetOp("nfd.deployNodeFeatureRules", true)},
		},
		{
			name:     "A errors: chart rule on, pci.device stripped, no worker rule",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNetOp("nfd.deployNodeFeatureRules", true)},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A silent: missing chart-rule key follows the chart default",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOpWithoutChartRuleKey,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"})},
		},
		{
			name:     "A warns: non-boolean chart-rule value",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNetOp("nfd.deployNodeFeatureRules", "true")},
			want: wantNFDNICWarningA,
		},
		{
			name:         "A warns: --dynamic chart rule",
			criteria:     nfdNICTestEKS,
			mutate:       []func(map[string]map[string]any){addNetOp},
			netOpDynamic: []string{"nfd.deployNodeFeatureRules"},
			want:         wantNFDNICWarningA,
		},
		{
			name:     "A errors: pattern without a star is exact, chart rule off",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"pci"})},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "A silent: pattern without a star is exact, chart rule on",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"pci"}),
				setNetOp("nfd.deployNodeFeatureRules", true)},
		},
		{
			name:     "A silent: rule with the bare label",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.sources.custom", []any{
					map[string]any{
						"name":   "my-nics",
						"labels": map[string]any{"pci-15b3.present": "true"},
					},
				})},
		},
		{
			name:     "B: network-operator disabled",
			criteria: nfdNICTestAKS,
			mutate:   []func(map[string]map[string]any){dropNetOp},
			want:     wantNFDNICWarningB,
		},
		{
			name:     "B silent: subset bundle",
			criteria: nfdNICTestAKS,
			mutate:   []func(map[string]map[string]any){dropNetOp},
			bundlers: []string{"nfd"},
		},
		{
			name:     "B silent: rule dropped",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNetOp,
				setNFD("worker.config.sources.custom", []any{})},
		},
		{
			name:     "nfd absent",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){func(values map[string]map[string]any) {
				delete(values, "nfd")
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			criteria := tt.criteria
			result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &criteria)
			if err != nil {
				t.Fatalf("BuildFromCriteria() error = %v", err)
			}
			var opts []config.Option
			if tt.bundlers != nil {
				opts = append(opts, config.WithBundlers(tt.bundlers))
			}
			b, err := New(WithConfig(config.NewConfig(opts...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			values, err := b.extractComponentValues(t.Context(), result)
			if err != nil {
				t.Fatalf("extractComponentValues() error = %v", err)
			}
			if _, ok := values["nfd"]; !ok {
				t.Fatalf("recipe %+v resolved without nfd", criteria)
			}
			for _, m := range tt.mutate {
				m(values)
			}

			r := &bundleRun{DefaultBundler: b}
			err = r.checkNFDNICLabelMismatch(values, map[string][]string{
				"nfd":              tt.dynamic,
				"network-operator": tt.netOpDynamic,
			})
			if tt.wantErr != "" {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if got := errorMessage(err); got != tt.wantErr {
					t.Errorf("error message = %q\nwant            %q", got, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("checkNFDNICLabelMismatch() error = %v", err)
			}

			var want []string
			if tt.want != "" {
				want = []string{tt.want}
			}
			if !slices.Equal(r.warnings, want) {
				t.Errorf("warnings = %q\nwant       %q", r.warnings, want)
			}
			switch tt.want {
			case "":
				wantRecordedWarnings(t, r)
			case wantNFDNICWarningA:
				wantRecordedWarnings(t, r, recordWant{code: warnNFDNICLabelRuleUnverified, component: nfdComponentName})
			case wantNFDNICWarningB:
				wantRecordedWarnings(t, r, recordWant{code: warnNFDNICLabelWithoutNetworkOperator, component: nfdComponentName})
			default:
				t.Fatalf("no recorded-warning expectation for %q", tt.want)
			}
		})
	}
}

// TestMakeNFDNICLabelMismatch drives both directions through Make: the
// user-facing paths are an overlay that adds network-operator to a recipe on
// base nfd values, and the AKS --set networkoperator:enabled=false opt-out
// without the matching nfd override.
func TestMakeNFDNICLabelMismatch(t *testing.T) {
	tests := []struct {
		name     string
		criteria recipe.Criteria
		edit     func(*testing.T, *recipe.RecipeResult)
		options  []config.Option
		want     string
		wantErr  string
	}{
		{
			name:     "A: overlay adds network-operator",
			criteria: nfdNICTestEKS,
			edit:     addNetworkOperatorRef,
			wantErr:  wantNFDNICErrorA,
		},
		{
			name:     "A: overlay adds network-operator, --dynamic nfd extraArgs",
			criteria: nfdNICTestEKS,
			edit:     addNetworkOperatorRef,
			options: []config.Option{
				config.WithDynamicValues(map[string][]string{"nfd": {"worker.extraArgs"}}),
			},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A: generic drops worker rule and republishes pci",
			criteria: nfdNICTestGeneric,
			options: []config.Option{
				config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
					{Component: "nfd", Path: "worker.config.sources.custom", Value: []any{}},
					{Component: "nfd", Path: "worker.config.core.noPublishFeatures", Value: []any{"kernel.config", "kernel.enabledmodule"}},
				}),
			},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:     "B: --set networkoperator:enabled=false",
			criteria: nfdNICTestAKS,
			options: []config.Option{
				config.WithValueOverrides(map[string]map[string]string{
					"networkoperator": {"enabled": "false"},
				}),
				// AKS bundles reject the keyless toleration nodewright would render.
				config.WithAcceleratedNodeTolerations([]corev1.Toleration{{
					Key:      "nvidia.com/gpu",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				}}),
			},
			want: wantNFDNICWarningB,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			criteria := tt.criteria
			result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &criteria)
			if err != nil {
				t.Fatalf("BuildFromCriteria() error = %v", err)
			}
			if tt.edit != nil {
				tt.edit(t, result)
			}
			opts := append([]config.Option{config.WithVersion("v-test")}, tt.options...)
			b, err := New(WithConfig(config.NewConfig(opts...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			output, err := b.Make(t.Context(), result, t.TempDir())
			if tt.wantErr != "" {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if got := errorMessage(err); got != tt.wantErr {
					t.Errorf("error message = %q\nwant            %q", got, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			if output.Deployment == nil {
				t.Fatal("Make() returned nil deployment info")
			}
			if !slices.Contains(output.Deployment.Notes, tt.want) {
				t.Errorf("deployment notes = %q, want an entry %q", output.Deployment.Notes, tt.want)
			}
		})
	}
}

// TestMake_ConcurrentCallsKeepWarningsApart runs one bundler into two
// output directories at once, where only one recipe warns.
func TestMake_ConcurrentCallsKeepWarningsApart(t *testing.T) {
	criteria := nfdNICTestEKS
	plain, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	warns, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	addNetworkOperatorRef(t, warns)

	b, err := New(WithConfig(config.NewConfig(
		config.WithVersion("v-test"),
		config.WithDynamicValues(map[string][]string{"nfd": {"worker.extraArgs"}}),
	)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipes := []*recipe.RecipeResult{plain, warns}
	notes := make([][]string, len(recipes))
	var g errgroup.Group
	for i, rr := range recipes {
		dir := t.TempDir()
		g.Go(func() error {
			out, makeErr := b.Make(t.Context(), rr, dir)
			if makeErr != nil {
				return makeErr
			}
			notes[i] = out.Deployment.Notes
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if slices.Contains(notes[0], wantNFDNICWarningA) {
		t.Errorf("plain recipe notes = %q, want no NFD NIC warning", notes[0])
	}
	if i := slices.Index(notes[1], wantNFDNICWarningA); i < 0 || slices.Contains(notes[1][i+1:], wantNFDNICWarningA) {
		t.Errorf("network-operator recipe notes = %q, want the NFD NIC warning exactly once", notes[1])
	}
}

// addNetworkOperatorRef adds network-operator to result the way an overlay
// does, by name, with the registry filling in the rest.
func addNetworkOperatorRef(t *testing.T, result *recipe.RecipeResult) {
	t.Helper()
	donorCriteria := nfdNICTestGeneric
	donor, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), &donorCriteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria(generic) error = %v", err)
	}
	ref := donor.GetComponentRef(networkOperatorComponentName)
	if ref == nil {
		t.Fatal("generic recipe resolved without network-operator")
	}
	added := recipe.ComponentRef{
		Name:           ref.Name,
		Namespace:      ref.Namespace,
		Chart:          ref.Chart,
		Type:           ref.Type,
		Source:         ref.Source,
		Version:        ref.Version,
		DependencyRefs: ref.DependencyRefs,
	}
	result.ComponentRefs = append(result.ComponentRefs, added)
	result.DeploymentOrder = append(result.DeploymentOrder, added.Name)
}

// errorMessage returns the outermost StructuredError's Message, or err.Error()
// for any other error, so tests compare the text without a wrapped cause.
func errorMessage(err error) string {
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
		return se.Message
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
