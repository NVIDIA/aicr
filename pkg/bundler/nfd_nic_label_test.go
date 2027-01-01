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
	wantNFDNICErrorBundledNFD = "network-operator is in this bundle and deploys its bundled NFD (nfd.enabled), " +
		"but the standalone nfd component is not in this bundle and network-operator's chart NodeFeatureRule " +
		"is off (nfd.deployNodeFeatureRules is false). After the bundled nfd-worker starts nothing labels the " +
		"NVIDIA NIC nodes, and the pods that select on feature.node.kubernetes.io/pci-15b3.present " +
		"(the NicClusterPolicy operands) leave them. Keep the standalone nfd component and select " +
		"components/nfd/values-nvidia-nics.yaml, or set network-operator nfd.deployNodeFeatureRules: true " +
		"so the chart rule can read pci.device."
	wantNFDNICErrorBundledNFDAKS = "network-operator is in this bundle and deploys its bundled NFD (nfd.enabled), " +
		"but the standalone nfd component is not in this bundle and network-operator's chart NodeFeatureRule " +
		"is off (nfd.deployNodeFeatureRules is false). After the bundled nfd-worker starts nothing labels the " +
		"NVIDIA NIC nodes, and the pods that select on feature.node.kubernetes.io/pci-15b3.present " +
		"(the NicClusterPolicy operands) leave them. Put the nfd-worker rule from " +
		"components/nfd/values-nvidia-nics-aks.yaml in network-operator " +
		"node-feature-discovery.worker.config.sources.custom, with network-operator nfd.deployNodeFeatureRules: false, " +
		"because the chart rule also labels the Ethernet VFs."
	wantNFDNICWarningClusterNFD = "Warning: network-operator is in this bundle with nfd.deployNodeFeatureRules false " +
		"and nfd.enabled false, and the standalone nfd component is not in this bundle. The cluster supplies " +
		"its own NFD, which this check cannot inspect. That NFD must label " +
		"feature.node.kubernetes.io/pci-15b3.present. Keep the standalone nfd component and select " +
		"components/nfd/values-nvidia-nics.yaml, or set network-operator nfd.deployNodeFeatureRules: true " +
		"so the chart rule can read pci.device. This is a warning, not an error, because the cluster's NFD " +
		"is outside this bundle."
	wantNFDNICWarningClusterNFDAKS = "Warning: network-operator is in this bundle with nfd.deployNodeFeatureRules false " +
		"and nfd.enabled false, and the standalone nfd component is not in this bundle. The cluster supplies " +
		"its own NFD, which this check cannot inspect. That NFD must label " +
		"feature.node.kubernetes.io/pci-15b3.present. Put the nfd-worker rule from " +
		"components/nfd/values-nvidia-nics-aks.yaml in the cluster's own NFD, with network-operator " +
		"nfd.deployNodeFeatureRules: false, because the chart rule also labels the Ethernet VFs. This is a warning, not an error, because the cluster's NFD " +
		"is outside this bundle."
	wantNFDNICWarningAKSChartRule = "Warning: network-operator is in this bundle with nfd.deployNodeFeatureRules true, " +
		"but this is an AKS recipe and nfd has no nfd-worker rule labelling " +
		"feature.node.kubernetes.io/pci-15b3.present (worker.config.sources.custom). The chart NodeFeatureRule " +
		"also labels the Ethernet VFs. Select components/nfd/values-nvidia-nics-aks.yaml as the nfd valuesFile, " +
		"or include its rule in a worker.config.sources.custom override, and set network-operator " +
		"nfd.deployNodeFeatureRules: false."
	wantNFDNICWarningAKSBothRules = "Warning: network-operator is in this bundle with nfd.deployNodeFeatureRules true, " +
		"but this is an AKS recipe and nfd already has an nfd-worker rule labelling " +
		"feature.node.kubernetes.io/pci-15b3.present (worker.config.sources.custom). The chart NodeFeatureRule " +
		"also labels the Ethernet VFs. Set network-operator nfd.deployNodeFeatureRules: false."
	wantNFDNICWarningAKSBundledBothRules = "Warning: network-operator is in this bundle with " +
		"nfd.deployNodeFeatureRules true, but this is an AKS recipe and its bundled NFD already has an nfd-worker " +
		"rule labelling feature.node.kubernetes.io/pci-15b3.present " +
		"(node-feature-discovery.worker.config.sources.custom). The chart NodeFeatureRule also labels the " +
		"Ethernet VFs. Set network-operator nfd.deployNodeFeatureRules: false."
	aksChartRuleWithoutNFD = "Warning: network-operator is in this bundle with nfd.deployNodeFeatureRules true, " +
		"and the standalone nfd component is not in this bundle. On AKS the chart NodeFeatureRule also labels the " +
		"Ethernet VFs. Put the nfd-worker rule from components/nfd/values-nvidia-nics-aks.yaml in "
	wantNFDNICWarningAKSBundledChartRule = aksChartRuleWithoutNFD + "network-operator " +
		"node-feature-discovery.worker.config.sources.custom, with network-operator nfd.deployNodeFeatureRules: false, " +
		"because the chart rule also labels the Ethernet VFs."
	wantNFDNICWarningAKSClusterChartRule = aksChartRuleWithoutNFD + "the cluster's own NFD, with network-operator " +
		"nfd.deployNodeFeatureRules: false, because the chart rule also labels the Ethernet VFs."
	wantNFDNICWarningBundledUnknown = "Warning: network-operator is in this bundle and the standalone nfd component " +
		"is not, but network-operator nfd.deployNodeFeatureRules or nfd.enabled cannot be evaluated. After " +
		"nfd-worker starts nothing in this bundle labels feature.node.kubernetes.io/pci-15b3.present unless the " +
		"chart rule is on and pci.device is published. "
	wantNFDNICWarningBundledUnknownStrip = wantNFDNICWarningBundledUnknown + "Add the nfd-worker rule from " +
		"components/nfd/values-nvidia-nics.yaml to node-feature-discovery.worker.config.sources.custom, or publish " +
		"pci.device again and set nfd.deployNodeFeatureRules: true. This is a warning, not an error, because those " +
		"values are not known at bundle time."
	wantNFDNICWarningBundledUnknownChartOff = wantNFDNICWarningBundledUnknown + "Keep the standalone nfd component " +
		"and select components/nfd/values-nvidia-nics.yaml, or set network-operator nfd.deployNodeFeatureRules: true " +
		"so the chart rule can read pci.device. This is a warning, not an error, because those values are not known " +
		"at bundle time."
	wantNFDNICWarningBundledDynamic = "Warning: network-operator is in this bundle and deploys its bundled NFD " +
		"(nfd.enabled), and a --dynamic path covers a label input under node-feature-discovery. " +
		"network-operator's chart NodeFeatureRule labels the NVIDIA NIC nodes only while that NFD publishes " +
		"pci.device, so an install-time value that strips it leaves feature.node.kubernetes.io/pci-15b3.present " +
		"unset. Keep pci.device published (node-feature-discovery.worker.config.core.noPublishFeatures), or include " +
		"the nfd-worker rule from components/nfd/values-nvidia-nics.yaml in " +
		"node-feature-discovery.worker.config.sources.custom."
	bundledNFDStripsPCI = "network-operator is in this bundle and deploys its bundled NFD (nfd.enabled), which " +
		"strips pci.device (node-feature-discovery.worker.config.core.noPublishFeatures), so network-operator's " +
		"chart NodeFeatureRule cannot label the NVIDIA NIC nodes, and the standalone nfd component is not in this " +
		"bundle. The pods that select on feature.node.kubernetes.io/pci-15b3.present (the NicClusterPolicy " +
		"operands) leave those nodes. "
	wantNFDNICErrorBundledStrip = bundledNFDStripsPCI + "Add the nfd-worker rule from " +
		"components/nfd/values-nvidia-nics.yaml to node-feature-discovery.worker.config.sources.custom, or " +
		"publish pci.device again and set nfd.deployNodeFeatureRules: true."
	wantNFDNICErrorBundledStripAKS = bundledNFDStripsPCI + "Add the nfd-worker rule from " +
		"components/nfd/values-nvidia-nics-aks.yaml to node-feature-discovery.worker.config.sources.custom."
	bundledNFDUnverified = " This is a warning, not an error, because network-operator sets worker.extraArgs, " +
		"worker.config.sources.pci, a labelsTemplate rule or a --dynamic label input under " +
		"node-feature-discovery, which this check does not evaluate."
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
	nfdNICTestMK8s = recipe.Criteria{
		Service: recipe.CriteriaServiceMK8s, Accelerator: recipe.CriteriaAcceleratorB300,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentInference,
		Platform: recipe.CriteriaPlatformDynamo,
	}
)

func TestCheckNFDNICLabelMismatch(t *testing.T) {
	addNetOp := func(values map[string]map[string]any) {
		values[networkOperatorComponentName] = map[string]any{
			"nfd": map[string]any{"enabled": false, "deployNodeFeatureRules": false},
		}
	}
	addNetOpWithoutChartRuleKey := func(values map[string]map[string]any) {
		values[networkOperatorComponentName] = map[string]any{
			"nfd": map[string]any{"enabled": false},
		}
	}
	dropNFD := func(values map[string]map[string]any) {
		delete(values, nfdComponentName)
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

	const (
		bundledStripPath  = "node-feature-discovery.worker.config.core.noPublishFeatures"
		bundledCustomPath = "node-feature-discovery.worker.config.sources.custom"
	)
	nicRule := []any{map[string]any{
		"name":   "my-nics",
		"labels": map[string]any{"pci-15b3.present": "true"},
	}}

	bundledChartRule := func(values map[string]map[string]any) {
		component.SetValueByPath(values[networkOperatorComponentName], "nfd.enabled", true)
		component.SetValueByPath(values[networkOperatorComponentName], "nfd.deployNodeFeatureRules", true)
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
			name:     "A errors: non-boolean chart-rule value while pci.device is stripped",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNetOp("nfd.deployNodeFeatureRules", "true")},
			wantErr: wantNFDNICErrorA,
		},
		{
			name:         "A errors: --dynamic chart rule while pci.device is stripped",
			criteria:     nfdNICTestEKS,
			mutate:       []func(map[string]map[string]any){addNetOp},
			netOpDynamic: []string{"nfd.deployNodeFeatureRules"},
			wantErr:      wantNFDNICErrorA,
		},
		{
			name:     "A warns: non-boolean chart-rule value while pci.device is published",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
				setNetOp("nfd.deployNodeFeatureRules", "true")},
			want: wantNFDNICWarningA,
		},
		{
			name:     "A warns: --dynamic chart rule while pci.device is published",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"})},
			netOpDynamic: []string{"nfd.deployNodeFeatureRules"},
			want:         wantNFDNICWarningA,
		},
		{
			name:     "A warns: chart rule on and --dynamic sources.custom",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp,
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
				setNetOp("nfd.deployNodeFeatureRules", true)},
			dynamic: []string{"worker.config.sources.custom"},
			want:    wantNFDNICWarningA,
		},
		{
			name:     "A warns: AKS chart rule on with pci published and no worker rule",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){
				setNFD("worker.config.sources.custom", []any{}),
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
				setNetOp("nfd.deployNodeFeatureRules", true),
			},
			want: wantNFDNICWarningAKSChartRule,
		},
		{
			name:     "A warns: AKS chart rule on with pci published and the worker rule kept",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){
				setNFD("worker.config.core.noPublishFeatures", []any{"kernel.config", "kernel.enabledmodule"}),
				setNetOp("nfd.deployNodeFeatureRules", true),
			},
			want: wantNFDNICWarningAKSBothRules,
		},
		{
			name:     "A silent: AKS chart rule on with pci.device stripped and the worker rule kept",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){
				setNetOp("nfd.deployNodeFeatureRules", true),
			},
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
			name:     "nfd absent: AKS cluster-supplied NFD warns",
			criteria: nfdNICTestAKS,
			mutate:   []func(map[string]map[string]any){dropNFD},
			want:     wantNFDNICWarningClusterNFDAKS,
		},
		{
			name:     "nfd absent: EKS cluster-supplied NFD warns",
			criteria: nfdNICTestEKS,
			mutate:   []func(map[string]map[string]any){addNetOp, dropNFD},
			want:     wantNFDNICWarningClusterNFD,
		},
		{
			name:     "nfd absent: AKS bundled NFD with chart rule off errors",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD,
				setNetOp("nfd.enabled", true)},
			wantErr: wantNFDNICErrorBundledNFDAKS,
		},
		{
			name:     "nfd absent: EKS bundled NFD with chart rule off errors",
			criteria: nfdNICTestEKS,
			mutate: []func(map[string]map[string]any){addNetOp, dropNFD,
				setNetOp("nfd.enabled", true)},
			wantErr: wantNFDNICErrorBundledNFD,
		},
		{
			name:     "nfd absent: subset bundle stays silent",
			criteria: nfdNICTestAKS,
			mutate:   []func(map[string]map[string]any){dropNFD},
			bundlers: []string{"network-operator"},
		},
		{
			name:     "nfd absent: MK8s B300 chart rule on stays silent",
			criteria: nfdNICTestMK8s,
			mutate:   []func(map[string]map[string]any){dropNFD},
		},
		{
			name:     "nfd absent: bundled NFD has the NIC rule, chart rule off",
			criteria: nfdNICTestMK8s,
			mutate: []func(map[string]map[string]any){dropNFD,
				setNetOp("nfd.deployNodeFeatureRules", false), setNetOp(bundledCustomPath, nicRule)},
		},
		{
			name:     "nfd absent: bundled NFD has the NIC rule and strips pci.device",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.*"}), setNetOp(bundledCustomPath, nicRule)},
		},
		{
			name:     "nfd absent: NIC rule of a disabled bundled NFD does not count",
			criteria: nfdNICTestMK8s,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.enabled", false),
				setNetOp("nfd.deployNodeFeatureRules", false), setNetOp(bundledCustomPath, nicRule)},
			want: wantNFDNICWarningClusterNFD,
		},
		{
			name:     "nfd absent: bundled NFD strips pci.device",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.device"})},
			wantErr: wantNFDNICErrorBundledStrip,
		},
		{
			name:     "nfd absent: bundled NFD strips pci.device, --dynamic chart rule",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.device"})},
			netOpDynamic: []string{"nfd.deployNodeFeatureRules"},
			wantErr:      wantNFDNICErrorBundledStrip,
		},
		{
			name:     "nfd absent: bundled NFD with an empty strip list stays silent",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{})},
		},
		{
			name:     "nfd absent: disabled bundled NFD's strip list does not count",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule, setNetOp("nfd.enabled", false),
				setNetOp(bundledStripPath, []any{"pci.device"})},
		},
		{
			name:     "nfd absent: bundled NFD strips pci.device, --dynamic strip list",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.device"})},
			netOpDynamic: []string{bundledStripPath},
			want:         "Warning: " + wantNFDNICErrorBundledStrip + bundledNFDUnverified,
		},
		{
			name:     "nfd absent: chart rule off, bundled NFD pci source labels by vendor",
			criteria: nfdNICTestMK8s,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.deployNodeFeatureRules", false),
				setNetOp("node-feature-discovery.worker.config.sources.pci", map[string]any{
					"deviceClassWhitelist": []any{"0200"},
					"deviceLabelFields":    []any{"vendor"},
				})},
			want: "Warning: " + wantNFDNICErrorBundledNFD + bundledNFDUnverified,
		},
		{
			name:     "nfd absent: AKS bundled NFD strips pci.device with the chart rule on",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.enabled", true),
				setNetOp("nfd.deployNodeFeatureRules", true), setNetOp(bundledStripPath, []any{"pci.device"})},
			wantErr: wantNFDNICErrorBundledStripAKS,
		},
		{
			name:     "nfd absent: AKS bundled NFD has the NIC rule and the chart rule is on",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.enabled", true),
				setNetOp("nfd.deployNodeFeatureRules", true), setNetOp(bundledCustomPath, nicRule)},
			want: wantNFDNICWarningAKSBundledBothRules,
		},
		{
			name:     "nfd absent: AKS bundled NFD has the NIC rule and the chart rule is on and --dynamic",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.enabled", true),
				setNetOp("nfd.deployNodeFeatureRules", true), setNetOp(bundledCustomPath, nicRule)},
			netOpDynamic: []string{"nfd.deployNodeFeatureRules"},
			want:         wantNFDNICWarningAKSBundledBothRules,
		},
		{
			name:     "nfd absent: AKS bundled NFD with the chart rule on",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD, setNetOp("nfd.enabled", true),
				setNetOp("nfd.deployNodeFeatureRules", true)},
			want: wantNFDNICWarningAKSBundledChartRule,
		},
		{
			name:     "nfd absent: AKS cluster-supplied NFD with the chart rule on",
			criteria: nfdNICTestAKS,
			mutate: []func(map[string]map[string]any){dropNFD,
				setNetOp("nfd.deployNodeFeatureRules", true)},
			want: wantNFDNICWarningAKSClusterChartRule,
		},
		{
			name:         "nfd absent: chart rule on, --dynamic bundled strip list",
			criteria:     nfdNICTestGeneric,
			mutate:       []func(map[string]map[string]any){dropNFD, bundledChartRule},
			netOpDynamic: []string{bundledStripPath},
			want:         wantNFDNICWarningBundledDynamic,
		},
		{
			name:     "nfd absent: --dynamic strip list of a disabled bundled NFD does not count",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp("nfd.enabled", false)},
			netOpDynamic: []string{bundledStripPath},
		},
		{
			name:     "nfd absent: MK8s B300 worker ignores noPublishFeatures",
			criteria: nfdNICTestMK8s,
			mutate: []func(map[string]map[string]any){dropNFD,
				setNetOp(bundledStripPath, []any{"pci.device"})},
		},
		{
			name:         "nfd absent: MK8s B300 worker ignores a --dynamic strip list",
			criteria:     nfdNICTestMK8s,
			mutate:       []func(map[string]map[string]any){dropNFD},
			netOpDynamic: []string{bundledStripPath},
		},
		{
			name:     "nfd absent: MK8s B300 chart rule off with a --dynamic strip list",
			criteria: nfdNICTestMK8s,
			mutate: []func(map[string]map[string]any){dropNFD,
				setNetOp("nfd.deployNodeFeatureRules", false)},
			netOpDynamic: []string{bundledStripPath},
			wantErr:      wantNFDNICErrorBundledNFD,
		},
		{
			name:         "nfd absent: MK8s B300 chart rule on with --dynamic custom rules",
			criteria:     nfdNICTestMK8s,
			mutate:       []func(map[string]map[string]any){dropNFD},
			netOpDynamic: []string{bundledCustomPath},
		},
		{
			name:     "nfd absent: bundled NFD strips pci.device and is --dynamic",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.device"})},
			netOpDynamic: []string{"nfd.enabled"},
			want:         wantNFDNICWarningBundledUnknownStrip,
		},
		{
			name:     "nfd absent: bundled NFD off but --dynamic strips pci.device",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule, setNetOp("nfd.enabled", false),
				setNetOp(bundledStripPath, []any{"pci.device"})},
			netOpDynamic: []string{"nfd.enabled"},
			want:         wantNFDNICWarningBundledUnknownStrip,
		},
		{
			name:         "nfd absent: bundled NFD and its strip list are both --dynamic",
			criteria:     nfdNICTestGeneric,
			mutate:       []func(map[string]map[string]any){dropNFD, bundledChartRule},
			netOpDynamic: []string{"nfd.enabled", bundledStripPath},
			want:         wantNFDNICWarningBundledUnknownStrip,
		},
		{
			name:     "nfd absent: --dynamic bundled NFD strips pci.device but has the NIC rule",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp(bundledStripPath, []any{"pci.device"}), setNetOp(bundledCustomPath, nicRule)},
			netOpDynamic: []string{"nfd.enabled"},
		},
		{
			name:     "nfd absent: --dynamic bundled NFD with the chart rule off",
			criteria: nfdNICTestGeneric,
			mutate: []func(map[string]map[string]any){dropNFD, bundledChartRule,
				setNetOp("nfd.deployNodeFeatureRules", false)},
			netOpDynamic: []string{"nfd.enabled"},
			want:         wantNFDNICWarningBundledUnknownChartOff,
		},
		{
			name:         "nfd absent: --dynamic bundled NFD with the chart rule on stays silent",
			criteria:     nfdNICTestGeneric,
			mutate:       []func(map[string]map[string]any){dropNFD, bundledChartRule},
			netOpDynamic: []string{"nfd.enabled"},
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
			err = r.checkNFDNICLabelMismatch(result, values, map[string][]string{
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
			case wantNFDNICWarningB:
				wantRecordedWarnings(t, r, recordWant{code: warnNFDNICLabelWithoutNetworkOperator, component: nfdComponentName})
			default:
				wantRecordedWarnings(t, r, recordWant{code: warnNFDNICLabelRuleUnverified, component: nfdComponentName})
			}
		})
	}
}

func TestBundledNFDStripsFeatures(t *testing.T) {
	for version, want := range map[string]bool{
		"25.7.0": false, "26.4.2": false, "26.7.0": true, "v26.7.1": true, "26.7.0-rc.1": true, "27.1.0": true, "": true,
	} {
		if got := bundledNFDStripsFeatures(version); got != want {
			t.Errorf("bundledNFDStripsFeatures(%q) = %v, want %v", version, got, want)
		}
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
