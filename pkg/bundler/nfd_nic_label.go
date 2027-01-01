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
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/valuepath"
	"github.com/Masterminds/semver/v3"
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

// network-operator chart-rule and bundled-NFD values read by
// checkNFDNICLabelMismatch. A missing key follows the chart default; AICR's
// values.yaml sets both false except on the marketplace MK8s B300 leaf.
const (
	networkOperatorDeployNodeFeatureRulesValuePath = "nfd.deployNodeFeatureRules"
	networkOperatorChartRuleDefault                = true
	networkOperatorNFDEnabledValuePath             = "nfd.enabled"
	networkOperatorBundledNFDDefault               = true
	networkOperatorBundledNFDValuePath             = "node-feature-discovery"
)

const nfdNICLabelUnverifiedSuffix = " This is a warning, not an error, because %s sets %s, %s, a " +
	"labelsTemplate rule or a --dynamic label input, or %s %s cannot be evaluated, " +
	"which this check does not evaluate."

// checkNFDNICLabelMismatch checks that network-operator and the producer of
// the Mellanox NIC label agree in the final bundle. With network-operator
// present, the label comes from an nfd-worker sources.custom rule, or from
// the chart NodeFeatureRule when nfd.deployNodeFeatureRules is true and
// pci.device is published. A bundle with neither producer is rejected.
// When the standalone nfd component is absent, the same inputs are read from
// network-operator's bundled NFD, and a cluster-supplied NFD is a warning. On
// AKS the chart rule also labels Ethernet VFs, so a published pci.device with
// that rule on is a warning, with or without the worker rule. Without
// network-operator, the worker rule makes a GPU Operator that manages the
// driver with GPUDirect RDMA and no host MOFED wait for a MOFED driver nothing
// installs; that direction only warns, and a subset bundle stays silent
// because the missing component may be deployed outside it.
//
// The check reads worker.config.core.noPublishFeatures, the static
// sources.custom labels, and network-operator nfd.deployNodeFeatureRules
// and nfd.enabled. worker.extraArgs (nfd-worker -options can replace the
// config), the built-in pci label source (deviceLabelFields [vendor] emits
// pci-15b3.present) and labelsTemplate rules are not replayed, so when any
// is set a missing producer is a warning instead of an error. So is a
// --dynamic path covering a label input, whose value is set at install time.
// Chart-rule uncertainty downgrades that error only when pci.device is
// published: a stripped pci.device cannot feed the chart rule either way.
func (r *bundleRun) checkNFDNICLabelMismatch(recipeResult *recipe.RecipeResult, componentValues map[string]map[string]any, dynamicValues map[string][]string) error {
	if r.Config == nil {
		return nil
	}
	aks := recipeResult != nil && recipeResult.Criteria != nil &&
		recipeResult.Criteria.Service == recipe.CriteriaServiceAKS
	rawNetOpValues, networkOperator := componentValues[networkOperatorComponentName]
	rawNFDValues, nfdPresent := componentValues[nfdComponentName]
	if !nfdPresent {
		return r.checkNFDNICLabelWithoutStandaloneNFD(recipeResult, aks, networkOperator, rawNetOpValues, dynamicValues)
	}
	nfdValues, normalized := nfdJSONShapedValues(rawNFDValues)
	hasRule := nfdLabelsMellanoxNIC(nfdValues)
	chartRuleOn, chartRuleEvaluable := true, true
	if networkOperator {
		netOpValues, netOpNormalized := nfdJSONShapedValues(rawNetOpValues)
		chartRuleOn, chartRuleEvaluable = networkOperatorChartNICRuleOn(netOpValues)
		if !netOpNormalized {
			chartRuleEvaluable = false
		}
	}
	pciPublished := !nfdStripsFeature(nfdValues, nfdPCIDeviceFeature)
	chartRuleProducesLabel := chartRuleOn && pciPublished
	dynamicChartRule := networkOperatorHasDynamicChartRule(dynamicValues[networkOperatorComponentName])
	dynamicLabelInput := nfdHasDynamicLabelInput(dynamicValues[nfdComponentName])

	var warning string
	var code warningCode
	switch {
	case networkOperator && !hasRule && !chartRuleProducesLabel:
		msg := nfdNICMissingProducerMessage()
		nfdEvaluable := normalized && !nfdHasUnreplayedLabelInputs(nfdValues) && !dynamicLabelInput
		chartEvaluable := chartRuleEvaluable && !dynamicChartRule
		// A stripped pci.device cannot feed the chart rule, so chart-rule
		// uncertainty does not downgrade the error in that case.
		evaluable := nfdEvaluable && (!pciPublished || chartEvaluable)
		if evaluable {
			return errors.New(errors.ErrCodeInvalidRequest, msg)
		}
		code = warnNFDNICLabelRuleUnverified
		warning = msg + fmt.Sprintf(nfdNICLabelUnverifiedSuffix,
			nfdComponentName, nfdWorkerExtraArgsValuePath, nfdPCISourceValuePath,
			networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath)
	case networkOperator && chartRuleProducesLabel && aks:
		code = warnNFDNICLabelRuleUnverified
		if hasRule {
			warning = aksRedundantChartRuleMessage(nfdComponentName, nfdCustomSourcesValuePath)
			break
		}
		warning = fmt.Sprintf(
			"%[1]s is in this bundle with %[2]s true, but this is an AKS recipe and %[3]s has no "+
				"nfd-worker rule labelling %[4]s (%[5]s). The chart NodeFeatureRule also labels the "+
				"Ethernet VFs. Select components/nfd/values-nvidia-nics-aks.yaml as the %[3]s valuesFile, "+
				"or include its rule in a %[5]s override, and set %[1]s %[2]s: false.",
			networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath,
			nfdComponentName, nfdMellanoxNICLabel, nfdCustomSourcesValuePath)
	case networkOperator && !hasRule && chartRuleOn && chartRuleEvaluable &&
		(dynamicLabelInput || dynamicChartRule):
		code = warnNFDNICLabelRuleUnverified
		warning = nfdNICMissingProducerMessage() + fmt.Sprintf(nfdNICLabelUnverifiedSuffix,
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

func nfdNICMissingProducerMessage() string {
	return fmt.Sprintf(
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
}

// aksRedundantChartRuleMessage describes an AKS bundle whose nfd-worker rule,
// at rulePath of component, already labels the NICs while the chart rule is on.
func aksRedundantChartRuleMessage(component, rulePath string) string {
	return fmt.Sprintf(
		"%[1]s is in this bundle with %[2]s true, but this is an AKS recipe and %[3]s already has an "+
			"nfd-worker rule labelling %[4]s (%[5]s). The chart NodeFeatureRule also labels the "+
			"Ethernet VFs. Set %[1]s %[2]s: false.",
		networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath,
		component, nfdMellanoxNICLabel, rulePath)
}

// bundledNFDStripsFeatures reports whether the nfd-worker that network-operator
// version bundles applies core.noPublishFeatures. The worker image of chart
// 26.7.0 is the first to; older ones, such as the 25.7.0 that MK8s B300 pins,
// ignore the key and publish every feature. A version that does not parse
// counts as current.
func bundledNFDStripsFeatures(version string) bool {
	v, err := semver.NewVersion(version)
	if err != nil {
		return true
	}
	return v.Major() > 26 || (v.Major() == 26 && v.Minor() >= 7)
}

// bundledNFDValuePath returns the network-operator values path that sets path
// on its bundled NFD.
func bundledNFDValuePath(path string) string {
	return networkOperatorBundledNFDValuePath + "." + path
}

// bundledNFDLabelInputs returns the network-operator values paths that can
// change which NIC labels the bundled NFD produces. The strip list is one only
// when the worker applies it.
func bundledNFDLabelInputs(stripsFeatures bool) []string {
	inputs := []string{
		bundledNFDValuePath(nfdCustomSourcesValuePath),
		bundledNFDValuePath(nfdWorkerExtraArgsValuePath),
		bundledNFDValuePath(nfdPCISourceValuePath),
	}
	if stripsFeatures {
		inputs = append(inputs, bundledNFDValuePath(nfdNoPublishFeaturesValuePath))
	}
	return inputs
}

// checkNFDNICLabelWithoutStandaloneNFD handles a bundle that ships
// network-operator without the standalone nfd component. MK8s B300 keeps
// the chart rule on and stays silent. Bundled NFD is rejected when it has no
// NIC rule of its own and the chart rule is off or cannot read pci.device. A
// cluster-supplied NFD is a warning because this check cannot inspect it. A
// component subset stays silent.
func (r *bundleRun) checkNFDNICLabelWithoutStandaloneNFD(recipeResult *recipe.RecipeResult, aks, networkOperator bool, rawNetOpValues map[string]any, dynamicValues map[string][]string) error {
	if !networkOperator || len(r.Config.Bundlers()) > 0 {
		return nil
	}
	netOpValues, netOpNormalized := nfdJSONShapedValues(rawNetOpValues)
	chartRuleOn, chartRuleEvaluable := networkOperatorChartNICRuleOn(netOpValues)
	bundledOn, bundledEvaluable := networkOperatorBundledNFDOn(netOpValues)
	if !netOpNormalized {
		chartRuleEvaluable = false
		bundledEvaluable = false
	}
	dynamicChartRule := networkOperatorHasDynamicChartRule(dynamicValues[networkOperatorComponentName])
	dynamicBundledNFD := dynamicPathCovers(dynamicValues[networkOperatorComponentName], networkOperatorNFDEnabledValuePath)
	chartRuleKnown := chartRuleEvaluable && !dynamicChartRule
	bundledKnown := bundledEvaluable && !dynamicBundledNFD

	bundledInUse := bundledOn && bundledKnown

	// The bundled NFD's settings count unless it is known to be off: a value
	// set at install time can still turn it on.
	var bundledNFDValues map[string]any
	if bundledOn || !bundledKnown {
		bundledNFDValues, _ = netOpValues[networkOperatorBundledNFDValuePath].(map[string]any)
	}
	bundledRule := nfdLabelsMellanoxNIC(bundledNFDValues)
	hasRule := bundledRule && bundledInUse
	stripsFeatures := true
	if recipeResult != nil {
		if ref := recipeResult.GetComponentRef(networkOperatorComponentName); ref != nil {
			stripsFeatures = bundledNFDStripsFeatures(ref.Version)
		}
	}
	// If the bundled NFD may or may not run, its own rule covers the case where
	// it does, so a strip then costs nothing.
	pciStripped := stripsFeatures && nfdStripsFeature(bundledNFDValues, nfdPCIDeviceFeature) &&
		(bundledInUse || !bundledRule)
	dynamicLabelInput := dynamicPathCovers(dynamicValues[networkOperatorComponentName],
		bundledNFDLabelInputs(stripsFeatures)...)
	labelInputsUnverified := nfdHasUnreplayedLabelInputs(bundledNFDValues) || dynamicLabelInput
	mayStripLater := stripsFeatures && dynamicLabelInput && !bundledRule && (bundledOn || !bundledKnown)

	aksRuleTarget := "the cluster's own NFD"
	if bundledOn && bundledEvaluable {
		aksRuleTarget = networkOperatorComponentName + " " + bundledNFDValuePath(nfdCustomSourcesValuePath)
	}
	aksRemedy := fmt.Sprintf("Put the nfd-worker rule from components/nfd/values-nvidia-nics-aks.yaml in %s, with "+
		"%s %s: false, because the chart rule also labels the Ethernet VFs",
		aksRuleTarget, networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath)
	genericRemedy := "Keep the standalone nfd component and select components/nfd/values-nvidia-nics.yaml, or set network-operator nfd.deployNodeFeatureRules: true so the chart rule can read pci.device"
	remedy := genericRemedy
	if aks {
		remedy = aksRemedy
	}
	stripRemedy := fmt.Sprintf("Add the nfd-worker rule from components/nfd/values-nvidia-nics.yaml to %s, "+
		"or publish %s again and set %s: true",
		bundledNFDValuePath(nfdCustomSourcesValuePath), nfdPCIDeviceFeature,
		networkOperatorDeployNodeFeatureRulesValuePath)
	if aks {
		stripRemedy = fmt.Sprintf("Add the nfd-worker rule from components/nfd/values-nvidia-nics-aks.yaml to %s",
			bundledNFDValuePath(nfdCustomSourcesValuePath))
	}

	switch {
	// With a worker rule present, a --dynamic chart rule still ships its static
	// value, so that value is judged as it is for the standalone component.
	case aks && chartRuleOn && chartRuleEvaluable && !pciStripped && (hasRule || !dynamicChartRule):
		warning := fmt.Sprintf(
			"%[1]s is in this bundle with %[2]s true, and the standalone %[3]s component is not in this bundle. "+
				"On AKS the chart NodeFeatureRule also labels the Ethernet VFs. %[4]s.",
			networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath,
			nfdComponentName, aksRemedy)
		if hasRule {
			warning = aksRedundantChartRuleMessage("its bundled NFD", bundledNFDValuePath(nfdCustomSourcesValuePath))
		}
		slog.Warn(warning, "network_operator_in_bundle", true, "nic_label_rule", hasRule)
		r.appendWarning(warnNFDNICLabelRuleUnverified, nfdComponentName, warning)
		return nil
	case bundledInUse && chartRuleOn && chartRuleKnown && !pciStripped && mayStripLater:
		warning := fmt.Sprintf(
			"%[1]s is in this bundle and deploys its bundled NFD (%[2]s), and a --dynamic path covers a label "+
				"input under %[3]s. %[1]s's chart NodeFeatureRule labels the NVIDIA NIC nodes only while that "+
				"NFD publishes %[4]s, so an install-time value that strips it leaves %[5]s unset. Keep %[4]s "+
				"published (%[6]s), or include the nfd-worker rule from components/nfd/values-nvidia-nics.yaml "+
				"in %[7]s.",
			networkOperatorComponentName, networkOperatorNFDEnabledValuePath, networkOperatorBundledNFDValuePath,
			nfdPCIDeviceFeature, nfdMellanoxNICLabel, bundledNFDValuePath(nfdNoPublishFeaturesValuePath),
			bundledNFDValuePath(nfdCustomSourcesValuePath))
		slog.Warn(warning, "network_operator_in_bundle", true, "nic_label_rule", false)
		r.appendWarning(warnNFDNICLabelRuleUnverified, nfdComponentName, warning)
		return nil
	case hasRule, chartRuleOn && chartRuleKnown && !pciStripped && !mayStripLater:
		return nil
	// A stripped pci.device cannot feed the chart rule, so chart-rule
	// uncertainty does not matter in that case.
	case pciStripped && bundledInUse:
		return r.reportBundledNFDMissingNICLabel(labelInputsUnverified, fmt.Sprintf(
			"%[1]s is in this bundle and deploys its bundled NFD (%[2]s), which strips %[3]s (%[4]s), so "+
				"%[1]s's chart NodeFeatureRule cannot label the NVIDIA NIC nodes, and the standalone %[5]s "+
				"component is not in this bundle. The pods that select on %[6]s (the NicClusterPolicy "+
				"operands) leave those nodes. %[7]s.",
			networkOperatorComponentName, networkOperatorNFDEnabledValuePath, nfdPCIDeviceFeature,
			bundledNFDValuePath(nfdNoPublishFeaturesValuePath), nfdComponentName, nfdMellanoxNICLabel, stripRemedy))
	case !chartRuleKnown || !bundledKnown:
		// Turning the chart rule on does not help when pci.device is stripped.
		if pciStripped || mayStripLater {
			remedy = stripRemedy
		}
		warning := fmt.Sprintf(
			"%[1]s is in this bundle and the standalone %[2]s component is not, but %[1]s %[3]s or %[4]s "+
				"cannot be evaluated. After nfd-worker starts nothing in this bundle labels %[5]s unless "+
				"the chart rule is on and pci.device is published. %[6]s. This is a warning, not an error, "+
				"because those values are not known at bundle time.",
			networkOperatorComponentName, nfdComponentName,
			networkOperatorDeployNodeFeatureRulesValuePath, networkOperatorNFDEnabledValuePath,
			nfdMellanoxNICLabel, remedy)
		slog.Warn(warning, "network_operator_in_bundle", true, "nic_label_rule", false)
		r.appendWarning(warnNFDNICLabelRuleUnverified, nfdComponentName, warning)
		return nil
	case bundledOn:
		msg := fmt.Sprintf(
			"%[1]s is in this bundle and deploys its bundled NFD (%[2]s), but the standalone %[3]s "+
				"component is not in this bundle and %[1]s's chart NodeFeatureRule is off (%[4]s is false). "+
				"After the bundled nfd-worker starts nothing labels the NVIDIA NIC nodes, and the pods that "+
				"select on %[5]s (the NicClusterPolicy operands) leave them. %[6]s.",
			networkOperatorComponentName, networkOperatorNFDEnabledValuePath, nfdComponentName,
			networkOperatorDeployNodeFeatureRulesValuePath, nfdMellanoxNICLabel, remedy)
		return r.reportBundledNFDMissingNICLabel(labelInputsUnverified, msg)
	default:
		warning := fmt.Sprintf(
			"%[1]s is in this bundle with %[2]s false and %[3]s false, and the standalone %[4]s "+
				"component is not in this bundle. The cluster supplies its own NFD, which this check cannot "+
				"inspect. That NFD must label %[5]s. %[6]s. This is a warning, not an error, because the "+
				"cluster's NFD is outside this bundle.",
			networkOperatorComponentName, networkOperatorDeployNodeFeatureRulesValuePath,
			networkOperatorNFDEnabledValuePath, nfdComponentName, nfdMellanoxNICLabel, remedy)
		slog.Warn(warning, "network_operator_in_bundle", true, "nic_label_rule", false)
		r.appendWarning(warnNFDNICLabelRuleUnverified, nfdComponentName, warning)
		return nil
	}
}

// reportBundledNFDMissingNICLabel rejects the bundle with msg. It only warns
// when unverified is true: the bundled NFD then sets label inputs that this
// check does not replay, and one of them may produce the label.
func (r *bundleRun) reportBundledNFDMissingNICLabel(unverified bool, msg string) error {
	if !unverified {
		return errors.New(errors.ErrCodeInvalidRequest, msg)
	}
	warning := msg + fmt.Sprintf(" This is a warning, not an error, because %s sets %s, %s, a labelsTemplate "+
		"rule or a --dynamic label input under %s, which this check does not evaluate.",
		networkOperatorComponentName, nfdWorkerExtraArgsValuePath, nfdPCISourceValuePath,
		networkOperatorBundledNFDValuePath)
	slog.Warn(warning, "network_operator_in_bundle", true, "nic_label_rule", false)
	r.appendWarning(warnNFDNICLabelRuleUnverified, nfdComponentName, warning)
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

// networkOperatorBundledNFDOn reports whether network-operator deploys its
// bundled NFD. A missing key follows the chart default. A non-boolean value
// is not evaluable.
func networkOperatorBundledNFDOn(values map[string]any) (on bool, evaluable bool) {
	v, state := valuepath.Lookup(values, networkOperatorNFDEnabledValuePath)
	switch state {
	case valuepath.Absent:
		return networkOperatorBundledNFDDefault, true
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
