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
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/valuepath"
)

// The nfd component name, values paths, stripped feature key, and label
// spellings read by checkNFDNICLabelMismatch. The Mellanox NIC label counts with
// or without its prefix, because nfd-master adds the prefix to an
// un-namespaced label.
const (
	nfdComponentName              = "nfd"
	nfdNoPublishFeaturesValuePath = "worker.config.core.noPublishFeatures"
	nfdCustomSourcesValuePath     = "worker.config.sources.custom"
	nfdWorkerExtraArgsValuePath   = "worker.extraArgs"
	nfdPCISourceValuePath         = "worker.config.sources.pci"
	nfdPCIDeviceFeature           = "pci.device"
	nfdMellanoxNICLabel           = "feature.node.kubernetes.io/pci-15b3.present"
	nfdMellanoxNICLabelUnprefixed = "pci-15b3.present"
)

// network-operator chart-rule values read by checkNFDNICLabelMismatch.
// A missing deployNodeFeatureRules key follows the chart default; AICR's
// values.yaml sets false.
const (
	networkOperatorDeployNodeFeatureRulesValuePath = "nfd.deployNodeFeatureRules"
	networkOperatorChartRuleDefault                = true
)

// checkNFDNICLabelMismatch checks that network-operator and the producer of
// the Mellanox NIC label agree in the final bundle. With network-operator
// present, the label comes from an nfd-worker sources.custom rule, or from
// the chart NodeFeatureRule when nfd.deployNodeFeatureRules is true and
// pci.device is published. A bundle with neither producer is rejected.
// Without network-operator, the worker rule makes a GPU Operator that manages
// the driver with GPUDirect RDMA and no host MOFED wait for a MOFED driver
// nothing installs; that direction only warns, and a subset bundle stays
// silent because network-operator may be deployed outside it.
//
// The check reads worker.config.core.noPublishFeatures, the static
// sources.custom labels, and network-operator nfd.deployNodeFeatureRules.
// worker.extraArgs (nfd-worker -options can replace the config), the
// built-in pci label source (deviceLabelFields [vendor] emits
// pci-15b3.present) and labelsTemplate rules are not replayed, so when any
// is set a missing producer is a warning instead of an error. So is a
// --dynamic path covering a label input, whose value is set at install time.
func (r *bundleRun) checkNFDNICLabelMismatch(componentValues map[string]map[string]any, dynamicValues map[string][]string) error {
	if r.Config == nil {
		return nil
	}
	rawNFDValues, ok := componentValues[nfdComponentName]
	if !ok {
		return nil
	}
	nfdValues, normalized := nfdJSONShapedValues(rawNFDValues)
	rawNetOpValues, networkOperator := componentValues[networkOperatorComponentName]
	hasRule := nfdLabelsMellanoxNIC(nfdValues)
	chartRuleOn, chartRuleEvaluable := true, true
	if networkOperator {
		netOpValues, netOpNormalized := nfdJSONShapedValues(rawNetOpValues)
		chartRuleOn, chartRuleEvaluable = networkOperatorChartNICRuleOn(netOpValues)
		if !netOpNormalized {
			chartRuleEvaluable = false
		}
	}
	chartRuleProducesLabel := chartRuleOn && !nfdStripsFeature(nfdValues, nfdPCIDeviceFeature)

	var warning string
	var code warningCode
	switch {
	case networkOperator && !hasRule && !chartRuleProducesLabel:
		msg := fmt.Sprintf(
			"%[1]s is in this bundle, but %[2]s has no nfd-worker rule labelling %[5]s (%[6]s), "+
				"and %[1]s's chart NodeFeatureRule cannot produce that label (%[7]s is false, or "+
				"%[2]s strips %[3]s in %[4]s). After nfd-worker restarts nothing labels the NVIDIA "+
				"NIC nodes, and the pods that select on that label (the NicClusterPolicy operands) "+
				"leave them. Select components/nfd/values-nvidia-nics.yaml "+
				"(values-nvidia-nics-aks.yaml on AKS) as the %[2]s valuesFile in the overlay that adds %[1]s, "+
				"or include its rule in a %[6]s override. Publishing %[3]s again by removing it from %[4]s "+
				"also needs %[1]s %[7]s: true; on AKS use the worker rule instead, because the chart "+
				"rule also labels the Ethernet VFs.",
			networkOperatorComponentName, nfdComponentName, nfdPCIDeviceFeature,
			nfdNoPublishFeaturesValuePath, nfdMellanoxNICLabel, nfdCustomSourcesValuePath,
			networkOperatorDeployNodeFeatureRulesValuePath)
		evaluable := normalized && chartRuleEvaluable && !nfdHasUnreplayedLabelInputs(nfdValues) &&
			!nfdHasDynamicLabelInput(dynamicValues[nfdComponentName]) &&
			!networkOperatorHasDynamicChartRule(dynamicValues[networkOperatorComponentName])
		if evaluable {
			return errors.New(errors.ErrCodeInvalidRequest, msg)
		}
		code = warnNFDNICLabelRuleUnverified
		warning = msg + fmt.Sprintf(" This is a warning, not an error, because %s sets %s, %s, a "+
			"labelsTemplate rule or a --dynamic label input, or %s %s cannot be evaluated, "+
			"which this check does not evaluate.",
			nfdComponentName, nfdWorkerExtraArgsValuePath, nfdPCISourceValuePath,
			networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath)
	case !networkOperator && hasRule && len(r.Config.Bundlers()) == 0:
		code = warnNFDNICLabelWithoutNetworkOperator
		warning = fmt.Sprintf(
			"%[1]s labels NVIDIA NIC nodes %[2]s (%[3]s), but %[4]s is not in this bundle. The GPU "+
				"Operator validator waits on those nodes for the %[4]s MOFED driver when the GPU Operator "+
				"manages the driver: %[5]s=true, %[6]s=true and driver.rdma.useHostMofed=false. Unless %[4]s "+
				"is installed outside this bundle, drop the rule with --set-json '%[1]s:%[3]s=[]', which "+
				"removes every nfd-worker custom rule.",
			nfdComponentName, nfdMellanoxNICLabel, nfdCustomSourcesValuePath,
			networkOperatorComponentName, gpuDriverEnabledValuePath, gpuDriverRDMAEnabledValuePath)
	default:
		return nil
	}

	slog.Warn(warning,
		"network_operator_in_bundle", networkOperator,
		"nic_label_rule", hasRule)
	r.appendWarning(code, nfdComponentName, warning)
	return nil
}

// nfdStripsFeature mirrors the noPublishFeatures match of the nfd-worker that
// recipes/registry.yaml pins: a pattern ending in "*" matches by prefix, any
// other pattern exactly.
func nfdStripsFeature(nfdValues map[string]any, feature string) bool {
	patterns, _ := valuepath.Get(nfdValues, nfdNoPublishFeaturesValuePath)
	list, _ := patterns.([]any)
	for _, p := range list {
		pattern, ok := p.(string)
		if !ok {
			continue
		}
		if prefix, wildcard := strings.CutSuffix(pattern, "*"); wildcard {
			if strings.HasPrefix(feature, prefix) {
				return true
			}
		} else if feature == pattern {
			return true
		}
	}
	return false
}

func nfdLabelsMellanoxNIC(nfdValues map[string]any) bool {
	rules, _ := valuepath.Get(nfdValues, nfdCustomSourcesValuePath)
	list, _ := rules.([]any)
	for _, r := range list {
		rule, ok := r.(map[string]any)
		if !ok {
			continue
		}
		labels, _ := rule["labels"].(map[string]any)
		_, prefixed := labels[nfdMellanoxNICLabel]
		_, unprefixed := labels[nfdMellanoxNICLabelUnprefixed]
		if prefixed || unprefixed {
			return true
		}
	}
	return false
}

// nfdJSONShapedValues returns nfdValues with every list as []any and every
// object as map[string]any. Typed SDK overrides (WithValueOverridesTypedPaths)
// keep the caller's Go types, such as []string, which the type assertions
// below would otherwise miss. It reports false, and returns the input
// unchanged, when the values do not round-trip through JSON.
func nfdJSONShapedValues(nfdValues map[string]any) (map[string]any, bool) {
	raw, err := json.Marshal(nfdValues)
	if err != nil {
		return nfdValues, false
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nfdValues, false
	}
	return out, true
}

// nfdHasUnreplayedLabelInputs reports whether the nfd values set label inputs
// that nfdLabelsMellanoxNIC cannot evaluate: any worker.extraArgs, any
// sources.pci configuration, or a sources.custom rule with a labelsTemplate.
func nfdHasUnreplayedLabelInputs(nfdValues map[string]any) bool {
	args, _ := valuepath.Get(nfdValues, nfdWorkerExtraArgsValuePath)
	if list, _ := args.([]any); len(list) > 0 {
		return true
	}
	pciSource, _ := valuepath.Get(nfdValues, nfdPCISourceValuePath)
	if cfg, _ := pciSource.(map[string]any); len(cfg) > 0 {
		return true
	}
	rules, _ := valuepath.Get(nfdValues, nfdCustomSourcesValuePath)
	list, _ := rules.([]any)
	for _, r := range list {
		rule, ok := r.(map[string]any)
		if !ok {
			continue
		}
		if tmpl, _ := rule["labelsTemplate"].(string); strings.TrimSpace(tmpl) != "" {
			return true
		}
	}
	return false
}

// nfdHasDynamicLabelInput reports whether a --dynamic nfd path covers, or lies
// under, a values path the label check reads.
func nfdHasDynamicLabelInput(dynamicPaths []string) bool {
	return dynamicPathCovers(dynamicPaths,
		nfdNoPublishFeaturesValuePath, nfdCustomSourcesValuePath,
		nfdWorkerExtraArgsValuePath, nfdPCISourceValuePath)
}

// networkOperatorChartNICRuleOn reports whether network-operator deploys its
// chart NodeFeatureRule. A missing key follows the chart default. A
// non-boolean value is not evaluable.
func networkOperatorChartNICRuleOn(values map[string]any) (on bool, evaluable bool) {
	v, state := valuepath.Lookup(values, networkOperatorDeployNodeFeatureRulesValuePath)
	switch state {
	case valuepath.Absent:
		return networkOperatorChartRuleDefault, true
	case valuepath.Blocked:
		return false, false
	case valuepath.Present:
		b, ok := v.(bool)
		if !ok {
			return false, false
		}
		return b, true
	default:
		return false, false
	}
}

// networkOperatorHasDynamicChartRule reports whether a --dynamic
// network-operator path covers nfd.deployNodeFeatureRules.
func networkOperatorHasDynamicChartRule(dynamicPaths []string) bool {
	return dynamicPathCovers(dynamicPaths, networkOperatorDeployNodeFeatureRulesValuePath)
}

func dynamicPathCovers(dynamicPaths []string, inputs ...string) bool {
	for _, d := range dynamicPaths {
		for _, in := range inputs {
			covers := d == in || strings.HasPrefix(in, d+".") ||
				strings.HasPrefix(d, in+".") || strings.HasPrefix(d, in+"[")
			if covers {
				return true
			}
		}
	}
	return false
}
