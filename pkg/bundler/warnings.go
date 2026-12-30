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
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/validations"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/header"
	"aicr.run/pkg/serializer"
)

// warningCode is the stable code a bundle warning carries in bundle-info.yaml.
// Codes are part of the v1 compatibility policy: adding one is additive, and
// renaming, removing, splitting or repurposing one is breaking. Each one has a row in the
// "Bundle warning codes" table in docs/user/bundling.md.
type warningCode string

const (
	warnSlurmAccountingOverrideDeprecated           warningCode = "SLURM_ACCOUNTING_OVERRIDE_DEPRECATED"
	warnUpgradeGuidanceUnavailable                  warningCode = "UPGRADE_GUIDANCE_UNAVAILABLE"
	warnGPUDriverInstallerExcluded                  warningCode = "GPU_DRIVER_INSTALLER_EXCLUDED"
	warnToolkitHardeningExcluded                    warningCode = "TOOLKIT_HARDENING_EXCLUDED"
	warnStorageClassUnresolved                      warningCode = "STORAGE_CLASS_UNRESOLVED"
	warnGatewaySourceRangesAnySource                warningCode = "GATEWAY_SOURCE_RANGES_ANY_SOURCE"
	warnGatewaySourceRangesDefaulted                warningCode = "GATEWAY_SOURCE_RANGES_DEFAULTED"
	warnGatewaySourceRangesIgnored                  warningCode = "GATEWAY_SOURCE_RANGES_IGNORED"
	warnGatewaySourceRangesNotDefaulted             warningCode = "GATEWAY_SOURCE_RANGES_NOT_DEFAULTED"
	warnDRAEvictionLabelDerived                     warningCode = "DRA_EVICTION_LABEL_DERIVED"
	warnDRAEvictionLabelRequired                    warningCode = "DRA_EVICTION_LABEL_REQUIRED"
	warnDRAEvictionNotConfigured                    warningCode = "DRA_EVICTION_NOT_CONFIGURED"
	warnGPUAllocationPolicyOverrideDeprecated       warningCode = "GPU_ALLOCATION_POLICY_OVERRIDE_DEPRECATED"
	warnPeermemReadinessGateDisabled                warningCode = "PEERMEM_READINESS_GATE_DISABLED"
	warnNRIManagementNamespaceOrphaned              warningCode = "NRI_MANAGEMENT_NAMESPACE_ORPHANED"
	warnNFDNICLabelRuleUnverified                   warningCode = "NFD_NIC_LABEL_RULE_UNVERIFIED"
	warnNFDNICLabelWithoutNetworkOperator           warningCode = "NFD_NIC_LABEL_WITHOUT_NETWORK_OPERATOR"
	warnNodewrightSetupOSUnpinned                   warningCode = "NODEWRIGHT_SETUP_OS_UNPINNED"
	warnPromQLSeriesEmpty                           warningCode = "PROMQL_SERIES_EMPTY"
	warnHostMofedWithoutNetworkOperator             warningCode = "HOST_MOFED_WITHOUT_NETWORK_OPERATOR"
	warnRDMANamespaceModeMismatch                   warningCode = "RDMA_NAMESPACE_MODE_MISMATCH"
	warnNVSentinelExternalRemediationRouting        warningCode = "NVSENTINEL_EXTERNAL_REMEDIATION_ROUTING"
	warnNVSentinelFileServerStorageClassUnverified  warningCode = "NVSENTINEL_FILE_SERVER_STORAGE_CLASS_UNVERIFIED"
	warnNVSentinelNodeValidationIncomplete          warningCode = "NVSENTINEL_NODE_VALIDATION_INCOMPLETE"
	warnNVSentinelPostRemediationTemplateUnverified warningCode = "NVSENTINEL_POST_REMEDIATION_TEMPLATE_UNVERIFIED"
	warnNVSentinelDatastorePrerequisitesUnverified  warningCode = "NVSENTINEL_DATASTORE_PREREQUISITES_UNVERIFIED"
	warnSnapshotSharedStorageClassUnresolved        warningCode = "SNAPSHOT_SHARED_STORAGE_CLASS_UNRESOLVED"
	warnMariaDBOperatorOwnershipUnverified          warningCode = "MARIADB_OPERATOR_OWNERSHIP_UNVERIFIED"
	warnNodewrightMonitorOmitted                    warningCode = "NODEWRIGHT_MONITOR_OMITTED"
	warnValidationWarning                           warningCode = "VALIDATION_WARNING"
)

// warningCatalog describes every code in one line. A record message that is
// blank after sanitizing falls back to its code's description, and
// VALIDATION_WARNING always uses its description, because the text a custom
// check returns is not guaranteed to be the same from run to run.
var warningCatalog = map[warningCode]string{
	warnSlurmAccountingOverrideDeprecated:           "A bundle-time slinky-slurm accounting.enabled override on a legacy recipe selects only customer-managed accounting; regenerate the recipe with --slurm-accounting-mode.",
	warnUpgradeGuidanceUnavailable:                  "A transition record could not be read, so this bundle carries no upgrade guidance; run aicr upgrade-check to review upgrade steps.",
	warnGPUDriverInstallerExcluded:                  "The GPU Operator is excluded while the snapshot observed no NVIDIA kernel driver, so nothing in this bundle installs one.",
	warnToolkitHardeningExcluded:                    "The component that delivers the NVIDIA container toolkit device-isolation hardening is excluded from this bundle.",
	warnStorageClassUnresolved:                      "The component renders a PVC without storageClassName and relies on the cluster default StorageClass.",
	warnGatewaySourceRangesAnySource:                "The inference gateway's allowed source ranges include an any-source CIDR, exposing it to the internet.",
	warnGatewaySourceRangesDefaulted:                "The inference gateway's source ranges were not set, or set to an empty list, so they default to private ranges.",
	warnGatewaySourceRangesIgnored:                  "Source ranges are set, but the inference gateway Service is not a LoadBalancer, so they do not apply.",
	warnGatewaySourceRangesNotDefaulted:             "The inference gateway Service is not a LoadBalancer, so the private default source ranges are not injected.",
	warnDRAEvictionLabelDerived:                     "dra-node-labeler derives the DRA eviction node label from GPU Feature Discovery; a GPU node GFD has not labeled runs no DRA kubelet plugin unless it already carries the label.",
	warnDRAEvictionLabelRequired:                    "The DRA eviction node label must be present on every GPU node pool.",
	warnDRAEvictionNotConfigured:                    "No DRA eviction node label is set, so the DRA kubelet plugin is not descheduled before a GPU driver container restart.",
	warnGPUAllocationPolicyOverrideDeprecated:       "A bundle-time override of GPU allocation-policy keys will be reported as recipe and cluster drift; move it to a recipe overlay.",
	warnPeermemReadinessGateDisabled:                "The GPU Operator installs the GPUDirect RDMA driver while readiness gating is disabled, so nothing waits for the network operator.",
	warnNRIManagementNamespaceOrphaned:              "The GPU Operator's NRI management allowlist names a namespace no component in this bundle deploys to.",
	warnNFDNICLabelRuleUnverified:                   "NFD has no rule labelling NVIDIA NIC nodes, and its label inputs cannot be checked at bundle time.",
	warnNFDNICLabelWithoutNetworkOperator:           "NFD labels NVIDIA NIC nodes, but the network operator is not in this bundle.",
	warnNodewrightSetupOSUnpinned:                   "Nodewright host setup supports only Ubuntu 24.04 on EKS, but the recipe does not require that OS.",
	warnPromQLSeriesEmpty:                           "A PromQL server is enabled, but no enabled component declares series for it and the bundle sets no runtimeMetrics.series, so its Prometheus keeps none.",
	warnHostMofedWithoutNetworkOperator:             "On AKS, the network operator is disabled by override without also overriding the GPU Operator's driver.rdma.useHostMofed to false.",
	warnRDMANamespaceModeMismatch:                   "The RDMA namespace mode does not match the bundle's network configuration.",
	warnNVSentinelExternalRemediationRouting:        "NVSentinel external remediation routing is incomplete or inconsistent.",
	warnNVSentinelFileServerStorageClassUnverified:  "The storage class for NVSentinel's file server cannot be verified at bundle time.",
	warnNVSentinelNodeValidationIncomplete:          "NVSentinel lifecycle-manager or its new-node validation is missing a prerequisite, or global.dryRun is true while new-node validation is active although lifecycle-manager ignores it.",
	warnNVSentinelPostRemediationTemplateUnverified: "NVSentinel's post-remediation validation template cannot be verified at bundle time.",
	warnNVSentinelDatastorePrerequisitesUnverified:  "The prerequisites of NVSentinel's datastore cannot be verified at bundle time.",
	warnSnapshotSharedStorageClassUnresolved:        "The shared storage class the snapshot component needs is not set.",
	warnMariaDBOperatorOwnershipUnverified:          "The bundle cannot verify which installation owns the MariaDB operator.",
	warnNodewrightMonitorOmitted:                    "The deployer cannot install the ServiceMonitor for nodewright-operator, so NKTP does not collect its metrics.",
	warnValidationWarning:                           "A component validation without its own code reported a warning; for directory output the bundle's Note: block carries its text.",
}

// builtInValidationCodes maps each built-in validation function that a stock
// registry entry runs at warning severity to its code. A finding from any
// other function, or from a function that replaced a built-in, is coded
// VALIDATION_WARNING.
var builtInValidationCodes = map[string]warningCode{
	"CheckHostMofedWithoutNetworkOperator":             warnHostMofedWithoutNetworkOperator,
	"CheckNodewrightSetupOS":                           warnNodewrightSetupOSUnpinned,
	"CheckRDMANamespaceModeCoherent":                   warnRDMANamespaceModeMismatch,
	"CheckNVSentinelExternalRemediationCoherent":       warnNVSentinelExternalRemediationRouting,
	"CheckNVSentinelFileServerStorageClass":            warnNVSentinelFileServerStorageClassUnverified,
	"CheckNVSentinelNodeValidationCoherent":            warnNVSentinelNodeValidationIncomplete,
	"CheckNVSentinelPostRemediationValidationCoherent": warnNVSentinelPostRemediationTemplateUnverified,
	"CheckNVSentinelDatastorePrerequisites":            warnNVSentinelDatastorePrerequisitesUnverified,
	"CheckSnapshotSharedStorageClass":                  warnSnapshotSharedStorageClassUnresolved,
	"CheckMariaDBOperatorOwnershipCoherence":           warnMariaDBOperatorOwnershipUnverified,
}

func validationWarningCode(f validations.Finding) warningCode {
	if code, ok := builtInValidationCodes[f.Function]; ok && f.BuiltIn {
		return code
	}
	return warnValidationWarning
}

// recordWarnings returns the warnings bundle-info.yaml records: sanitized,
// sorted by code, component and message, with exact duplicates dropped. The
// console keeps its own order and text, so this works on copies. It returns nil
// when there are none, which keeps a record without warnings byte-identical to
// one written before warnings were recorded.
func recordWarnings(records []bundleinfo.Warning) []bundleinfo.Warning {
	if len(records) == 0 {
		return nil
	}
	out := make([]bundleinfo.Warning, 0, len(records))
	for _, w := range records {
		code := warningCode(w.Code)
		message := warningCatalog[code]
		if code != warnValidationWarning {
			if text := sanitizeWarningText(strings.TrimPrefix(w.Message, warningNotePrefix)); text != "" {
				message = text
			}
		}
		out = append(out, bundleinfo.Warning{
			Code:      w.Code,
			Component: sanitizeWarningText(w.Component),
			Message:   message,
		})
	}
	slices.SortFunc(out, func(a, b bundleinfo.Warning) int {
		if c := strings.Compare(a.Code, b.Code); c != 0 {
			return c
		}
		if c := strings.Compare(a.Component, b.Component); c != 0 {
			return c
		}
		return strings.Compare(a.Message, b.Message)
	})
	return slices.Compact(out)
}

// sanitizeWarningText makes text safe to print to a terminal: it replaces
// invalid UTF-8 and escapes control characters and invisible format
// characters (bidi overrides, zero-width characters) rather than dropping
// them. Markup is kept, so HTML or Markdown renderers must escape it. A backslash is kept as is, so a real newline and the two characters
// "\n" sanitize to the same text.
func sanitizeWarningText(s string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, "\uFFFD"))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.Is(unicode.Cf, r) && r > 0xFFFF:
			fmt.Fprintf(&b, `\U%08x`, r)
		case unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// withRecordedWarnings sets info.Warnings unless that would take the record
// over bundleinfo's size limit or cannot be serialized, in which case it
// records none and logs how many it left out. Warnings are advisory, so they
// must never be the reason a bundle that fits today fails to write; for
// directory output the Note: block still lists them.
func withRecordedWarnings(info *bundleinfo.BundleInfo, warnings []bundleinfo.Warning) {
	info.Warnings = nil
	if len(warnings) == 0 {
		return
	}
	candidate := *info
	candidate.APIVersion = header.StableGroupVersion
	candidate.Kind = string(header.KindBundleInfo)
	candidate.Warnings = warnings
	data, err := serializer.MarshalYAMLDeterministic(&candidate)
	if err != nil {
		slog.Warn("bundle-info.yaml records no warnings: they could not be serialized",
			"omitted", len(warnings),
			"error", err)
		return
	}
	if int64(len(data)) <= defaults.MaxBundleInfoBytes {
		info.Warnings = warnings
		return
	}
	slog.Warn("bundle-info.yaml records no warnings: recording them would exceed its size limit",
		"omitted", len(warnings),
		"limit", defaults.MaxBundleInfoBytes)
}
