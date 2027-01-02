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

package fingerprint

import (
	"log/slog"
	"slices"
	"sort"
	"strings"

	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/oskind"
)

// Subtype names referenced from collector outputs, kept as local constants
// because the collector packages keep them unexported.
const (
	serviceOKE              = "oke"
	serviceLKE              = "lke"
	serviceNVKE             = "nvke"
	subtypeK8sServer        = "server"
	subtypeK8sNode          = "node"
	subtypeGPUHardware      = "hardware"
	subtypeOSRelease        = "release"
	subtypeTopologySummary  = "summary"
	subtypeTopologyLabel    = "label"
	keyK8sNodeProvider      = "provider"
	keyGPUHardwareSKU       = "model"
	keyOSReleaseID          = "ID"
	keyOSReleaseVersionID   = "VERSION_ID"
	keyTopologyNodeCount    = "node-count"
	labelKeyRegion          = "topology.kubernetes.io/region"
	sourceServiceProvider   = "k8s.node.provider"
	sourceAcceleratorPCI    = "gpu.hardware.model"
	sourceOSRelease         = "os.release"
	sourceK8sServerVersion  = "k8s.server.version"
	sourceTopologyNodeCount = "nodeTopology.summary.node-count"
	sourceTopologyRegion    = "nodeTopology.label." + labelKeyRegion
	sourceTopologyGPU       = "nodeTopology.label." + labelKeyGPUProduct
	labelKeyGPUProduct      = "nvidia.com/gpu.product"
	noteMultiRegion         = "multi-region"
	noteMultiGPU            = "multi-gpu"
	noteUnknownSKU          = "unknown-sku"
)

// FromMeasurements builds a Fingerprint from a snapshot's measurement
// slice. Dimensions whose source signal is missing keep their zero
// value (empty string for Dimension/OSDimension, 0 for IntDimension);
// callers compare those against criteria using Match, which treats
// missing fingerprint values as "unknown" rather than "mismatched."
func FromMeasurements(measurements []*measurement.Measurement) *Fingerprint {
	fp := &Fingerprint{}
	var topo, gpu *measurement.Measurement
	for _, m := range measurements {
		if m == nil {
			continue
		}
		switch m.Type {
		case measurement.TypeK8s:
			populateFromK8s(fp, m)
		case measurement.TypeGPU:
			gpu = m
		case measurement.TypeOS:
			populateFromOS(fp, m)
		case measurement.TypeNodeTopology:
			populateFromTopology(fp, m)
			topo = m
		case measurement.TypeSystemD:
			// systemd measurements do not contribute to the cluster
			// fingerprint; intentionally skipped.
		case measurement.TypeNetworkTopology:
			// network topology measurements describe per-group hardware
			// (PFs, rails, RDMA capabilities) that doesn't currently feed
			// any fingerprint dimension; intentionally skipped. Phase 4
			// (multi-group support) will revisit this to derive multi-gpu
			// from distinct `identity.gpuType` Context values.
		}
	}
	if topo != nil {
		reconcileAccelerator(fp, topo)
		reconcileManagedService(fp, topo)
		reconcileMistralService(fp, topo)
	}
	if gpu != nil {
		populatePCIDiscovery(fp, gpu)
	}
	return fp
}

// reconcileManagedService requires a managed node-group label as well as the
// Nebius provider: a Nebius VM alone does not identify Managed Kubernetes.
func reconcileManagedService(fp *Fingerprint, topo *measurement.Measurement) {
	if fp.Service.Value != "nebius" && !strings.HasPrefix(fp.Service.Value, "nebius://") {
		return
	}
	const label = "nebius.com/node-group-id"
	st := topo.GetSubtype(subtypeTopologyLabel)
	if st == nil {
		return
	}
	for _, value := range distinctLabelValues(st, label) {
		if strings.HasPrefix(value, "mk8snodegroup-") && len(value) > len("mk8snodegroup-") {
			fp.Service = Dimension{Value: string(recipe.CriteriaServiceMK8s), Source: "nodeTopology.label." + label}
			return
		}
	}
}

// reconcileMistralService requires a Mistral node-pool label as well as the
// Metal3 provider: Metal3 alone identifies only the bare-metal provisioner.
func reconcileMistralService(fp *Fingerprint, topo *measurement.Measurement) {
	if fp.Service.Value != string(recipe.CriteriaServiceMetal3) && !strings.HasPrefix(fp.Service.Value, "metal3://") {
		return
	}
	const label = "mistralcompute.ai/node-pool"
	st := topo.GetSubtype(subtypeTopologyLabel)
	if st == nil {
		return
	}
	for _, value := range distinctLabelValues(st, label) {
		if value != "" {
			fp.Service = Dimension{Value: string(recipe.CriteriaServiceMistral), Source: "nodeTopology.label." + label}
			return
		}
	}
}

// populatePCIDiscovery records the PCI device-ID–derived SKU from the GPU
// "hardware" subtype. The descriptive SKU always populates GPUModel (the
// real hardware, supported or not). The matching Accelerator dimension is
// only backfilled when (a) no higher-priority source already resolved it
// and (b) the node is not heterogeneous:
//   - a recipe-supported SKU sets the matching Accelerator value, so a
//     driver-less, unlabeled node still matches recipes for supported GPUs;
//   - an unsupported SKU never enters the matching dimension (which would
//     skew Fingerprint.Match / ToCriteria) but records the unknown-sku note
//     so "GPU present but unsupported" stays visible — mirroring the
//     topology path in reconcileAccelerator. The descriptive SKU is in
//     GPUModel either way.
func populatePCIDiscovery(fp *Fingerprint, gpu *measurement.Measurement) {
	st := gpu.GetSubtype(subtypeGPUHardware)
	if st == nil {
		return
	}
	sku, err := st.GetString(keyGPUHardwareSKU)
	if err != nil || sku == "" {
		return
	}
	fp.GPUModel = Dimension{Value: sku, Source: sourceAcceleratorPCI}

	// Don't disturb a higher-priority resolution (label-resolved value or
	// the multi-gpu note from a heterogeneous topology).
	if fp.Accelerator.Value != "" || fp.Accelerator.Note == noteMultiGPU {
		return
	}
	if isSupportedAccelerator(sku) {
		fp.Accelerator = Dimension{Value: sku, Source: sourceAcceleratorPCI}
		return
	}
	// GPU present but its SKU is outside the recipe-supported enum. Preserve
	// the unknown-sku signal unless the topology source already set one.
	if fp.Accelerator.Note == "" {
		fp.Accelerator = Dimension{Source: sourceAcceleratorPCI, Note: noteUnknownSKU}
	}
}

// isSupportedAccelerator reports whether sku is in the static OSS
// recipe-accelerator enum. Used to gate the PCI backfill of the matching
// Accelerator dimension; descriptive SKUs outside the enum still surface via
// GPUModel.
func isSupportedAccelerator(sku string) bool {
	return slices.Contains(recipe.GetCriteriaAcceleratorTypes(), sku)
}

// reconcileAccelerator resolves the matching Accelerator dimension from the
// cluster-wide nvidia.com/gpu.product labels (set by GPU Feature Discovery).
// The label is the primary source: it reflects every GPU node, so a
// heterogeneous cluster (e.g. half H100, half L40) is surfaced as multi-gpu
// rather than claimed homogeneous. The per-node PCI device ID is a lower-
// priority fallback applied afterward by populatePCIDiscovery.
//
// Resolution order:
//   - Topology shows multiple GPU SKUs (disambiguated keys) → record
//     multi-gpu note, clear Value.
//   - Topology shows one recognized GPU SKU → set it.
//   - Topology label present but unrecognized → record unknown-sku via the
//     topology source (the PCI fallback may still refine this later).
func reconcileAccelerator(fp *Fingerprint, topo *measurement.Measurement) {
	st := topo.GetSubtype(subtypeTopologyLabel)
	if st == nil {
		return
	}

	if topology.HasLosslessReadings(st) {
		reconcileAcceleratorFromItems(fp, st)
		return
	}

	if hasMultiValueKeys(st, labelKeyGPUProduct) {
		var products []string
		for k, v := range st.Data {
			if strings.HasPrefix(k, labelKeyGPUProduct+".") {
				product, _ := parseLabelEncoding(v.String())
				products = append(products, product)
			}
		}
		if sku := commonGPUSKU(products); sku != "" {
			fp.Accelerator = Dimension{Value: sku, Source: sourceTopologyGPU}
			return
		}
		fp.Accelerator = Dimension{Source: sourceTopologyGPU, Note: noteMultiGPU}
		return
	}
	if fp.Accelerator.Value != "" {
		return
	}
	raw, err := st.GetString(labelKeyGPUProduct)
	if err != nil || raw == "" {
		return
	}
	product, _ := parseLabelEncoding(raw)
	if sku := ParseGPUSKU(product); sku != "" {
		fp.Accelerator = Dimension{Value: sku, Source: sourceTopologyGPU}
		return
	}
	// Topology label present but unrecognized — mark unknown-sku via the
	// topology source so registry staleness is visible in the snapshot.
	if fp.Accelerator.Note == "" {
		fp.Accelerator = Dimension{Source: sourceTopologyGPU, Note: noteUnknownSKU}
	}
}

// reconcileAcceleratorFromItems is the lossless-encoding path. It matches the
// label key exactly, so a distinct label whose name merely shares the
// nvidia.com/gpu.product prefix can no longer be counted as a second value and
// clear the accelerator with a spurious multi-gpu note.
func reconcileAcceleratorFromItems(fp *Fingerprint, st *measurement.Subtype) {
	values := distinctLabelValues(st, labelKeyGPUProduct)
	sku := commonGPUSKU(values)
	if len(values) > 1 && sku == "" {
		fp.Accelerator = Dimension{Source: sourceTopologyGPU, Note: noteMultiGPU}
		return
	}
	if fp.Accelerator.Value != "" || len(values) == 0 {
		return
	}
	if sku != "" {
		fp.Accelerator = Dimension{Value: sku, Source: sourceTopologyGPU}
		return
	}
	if fp.Accelerator.Note == "" {
		fp.Accelerator = Dimension{Source: sourceTopologyGPU, Note: noteUnknownSKU}
	}
}

// commonGPUSKU returns the SKU every gpu.product value maps to, or "" when the
// values name different SKUs or any of them is unrecognized. Nodes with the
// same GPU can report different values: GPU Feature Discovery appends the MIG
// profile ("-MIG-1g.10gb") or "-SHARED" on the nodes that use them.
func commonGPUSKU(products []string) string {
	common := ""
	for _, product := range products {
		sku := ParseGPUSKU(product)
		if sku == "" || (common != "" && sku != common) {
			return ""
		}
		common = sku
	}
	return common
}

// distinctLabelValues returns the sorted distinct values of one label key.
// Decode failures degrade to no values: the fingerprint is advisory and must
// never fail a caller that has no way to handle an error.
func distinctLabelValues(st *measurement.Subtype, key string) []string {
	readings, err := topology.LabelReadings(st)
	if err != nil {
		slog.Debug("topology label readings could not be decoded; fingerprint dimension left empty",
			slog.String("label", key), slog.String("error", err.Error()))
		return nil
	}
	seen := make(map[string]struct{})
	var values []string
	for _, r := range readings {
		if r.Key != key {
			continue
		}
		if _, dup := seen[r.Value]; dup {
			continue
		}
		seen[r.Value] = struct{}{}
		values = append(values, r.Value)
	}
	sort.Strings(values)
	return values
}

// parseLabelEncoding splits the topology collector's label value
// encoding ("<value>|<node1,node2,...>") into its two halves. Returns
// the entire input as value and an empty node list when no separator
// is present.
func parseLabelEncoding(raw string) (value, nodes string) {
	if before, after, ok := strings.Cut(raw, "|"); ok {
		return before, after
	}
	return raw, ""
}

// hasMultiValueKeys reports whether the label subtype contains
// disambiguated keys (`<label>.<value>`) for the given label name,
// which the topology collector emits when nodes carry the label with
// differing values.
func hasMultiValueKeys(st *measurement.Subtype, label string) bool {
	prefix := label + "."
	count := 0
	for k := range st.Data {
		if strings.HasPrefix(k, prefix) {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}

func populateFromK8s(fp *Fingerprint, m *measurement.Measurement) {
	if st := m.GetSubtype(subtypeK8sServer); st != nil {
		if v, err := st.GetString(measurement.KeyVersion); err == nil && v != "" {
			fp.K8sVersion = Dimension{
				Value:  strings.TrimPrefix(v, "v"),
				Source: sourceK8sServerVersion,
			}
		}
	}
	if st := m.GetSubtype(subtypeK8sNode); st != nil {
		if v, err := st.GetString(keyK8sNodeProvider); err == nil && v != "" {
			fp.Service = Dimension{Value: normalizeProviderID(v), Source: sourceServiceProvider}
		}
	}
}

func populateFromOS(fp *Fingerprint, m *measurement.Measurement) {
	st := m.GetSubtype(subtypeOSRelease)
	if st == nil {
		return
	}
	id, _ := st.GetString(keyOSReleaseID)
	kind := normalizeOSID(id)
	if kind == "" {
		// Avoid emitting a Version with no recognized Value — auditors
		// reading "version: 9.4" with no kind have no actionable
		// signal, and verifier Markdown would render confusingly.
		return
	}
	version, _ := st.GetString(keyOSReleaseVersionID)
	fp.OS = OSDimension{
		Value:   kind,
		Version: version,
		Source:  sourceOSRelease,
	}
}

func populateFromTopology(fp *Fingerprint, m *measurement.Measurement) {
	if st := m.GetSubtype(subtypeTopologySummary); st != nil {
		if count, err := st.GetInt64(keyTopologyNodeCount); err == nil {
			fp.NodeCount = IntDimension{
				Value:  int(count),
				Source: sourceTopologyNodeCount,
			}
		}
	}
	if region, multi := extractRegion(m); region != "" {
		fp.Region = Dimension{Value: region, Source: sourceTopologyRegion}
	} else if multi {
		fp.Region = Dimension{Source: sourceTopologyRegion, Note: noteMultiRegion}
	}
	if st := m.GetSubtype(subtypeTopologyLabel); st != nil {
		fp.GPUNodeCount = IntDimension{
			Value:  countGPUNodes(st),
			Source: sourceTopologyGPU,
		}
	}
}

// countGPUNodes returns the number of distinct nodes carrying the
// nvidia.com/gpu.product label (either as a single aggregated key or
// as disambiguated `.<value>` keys for heterogeneous clusters). The
// label value is encoded as "<value>|<node1,node2,...>" so the node
// list is parsed out and unioned across all matching keys.
func countGPUNodes(st *measurement.Subtype) int {
	if topology.HasLosslessReadings(st) {
		return countGPUNodesFromItems(st)
	}
	nodes := make(map[string]struct{})
	prefix := labelKeyGPUProduct + "."
	for k, v := range st.Data {
		if k != labelKeyGPUProduct && !strings.HasPrefix(k, prefix) {
			continue
		}
		_, nodeList := parseLabelEncoding(v.String())
		if nodeList == "" {
			continue
		}
		for n := range strings.SplitSeq(nodeList, ",") {
			n = strings.TrimSpace(n)
			if n != "" {
				nodes[n] = struct{}{}
			}
		}
	}
	return len(nodes)
}

// countGPUNodesFromItems sums the per-reading node counts. A node carries one
// value of a given label, so the values partition the nodes and the sum is the
// true total — including nodes withheld from the rendered list by
// --max-nodes-per-entry, which the Data path cannot see and therefore
// under-reports as the cap.
func countGPUNodesFromItems(st *measurement.Subtype) int {
	readings, err := topology.LabelReadings(st)
	if err != nil {
		slog.Debug("topology label readings could not be decoded; GPU node count left at zero",
			slog.String("error", err.Error()))
		return 0
	}
	total := 0
	for _, r := range readings {
		if r.Key == labelKeyGPUProduct {
			total += r.NodeCount
		}
	}
	return total
}

// extractRegion reads the topology.kubernetes.io/region label value
// from the topology measurement's "label" subtype. The topology
// collector encodes single-valued labels under the plain key with
// value "<region>|<node-list>"; when the cluster spans multiple
// regions the collector disambiguates by appending ".<value>" to the
// key, in which case extractRegion returns ("", true) so the caller
// can record the multi-region note without picking arbitrarily.
func extractRegion(m *measurement.Measurement) (region string, multi bool) {
	st := m.GetSubtype(subtypeTopologyLabel)
	if st == nil {
		return "", false
	}
	if topology.HasLosslessReadings(st) {
		values := distinctLabelValues(st, labelKeyRegion)
		switch len(values) {
		case 0:
			return "", false
		case 1:
			return values[0], false
		default:
			return "", true
		}
	}
	if hasMultiValueKeys(st, labelKeyRegion) {
		return "", true
	}
	raw, err := st.GetString(labelKeyRegion)
	if err != nil || raw == "" {
		return "", false
	}
	value, _ := parseLabelEncoding(raw)
	return value, false
}

// normalizeProviderID maps a raw Kubernetes spec.providerID (or an already-
// normalized name stored by the collector) to the service type string used in
// recipe criteria. OKE nodes can appear in four forms:
//   - "ocid1.instance.oc1..." — bare OCID (no scheme); what K8s stores natively
//   - "oci://ocid1.instance.oc1..." — full scheme URL; the collector normalizes
//     this to "oke" via parseProvider, but hand-crafted snapshots may carry it
//   - "oci" — bare string stored by the collector before the "oci://" → "oke"
//     mapping existed
//   - "oke" — already normalized; pass through
//
// Akamai Cloud / Linode LKE nodes carry "linode://<instance-id>"; the collector
// normalizes this to "lke" via parseProvider, but hand-crafted snapshots may
// carry the raw "linode://..." URL or the bare "linode" string.
//
// NVIDIA Kubernetes Engine nodes carry "nico://<uuid>" on Forge/NICo bare metal,
// "vxnip://<machine-uid>" on hosts the VXNIP Cluster API provider provisions,
// and "launchlayer://<vpc-id>/instance/<instance-id>" on LaunchLayer-provisioned
// hosts; all three normalize to "nvke" the same way.
//
// The vxnip and launchlayer mappings assume no other service AICR supports is
// provisioned through those backends; a cluster that is not NVKE must pass
// --service.
func normalizeProviderID(v string) string {
	if strings.HasPrefix(v, "ocid1.") {
		return serviceOKE
	}
	if strings.HasPrefix(v, "oci://") {
		return serviceOKE
	}
	if v == "oci" {
		return serviceOKE
	}
	if strings.HasPrefix(v, "linode://") {
		return serviceLKE
	}
	if v == "linode" {
		return serviceLKE
	}
	if strings.HasPrefix(v, "nico://") {
		return serviceNVKE
	}
	if v == "nico" {
		return serviceNVKE
	}
	if strings.HasPrefix(v, "vxnip://") {
		return serviceNVKE
	}
	if v == "vxnip" {
		return serviceNVKE
	}
	if strings.HasPrefix(v, "launchlayer://") {
		return serviceNVKE
	}
	if v == "launchlayer" {
		return serviceNVKE
	}
	return v
}

// normalizeOSID maps an /etc/os-release ID value to the
// recipe.CriteriaOSType enum. Returns "" for IDs that do not match a
// supported OS kind so callers treat them as "fingerprint did not
// detect this dimension" rather than fabricating a match.
func normalizeOSID(id string) string {
	v := strings.ToLower(strings.TrimSpace(id))
	switch v {
	case oskind.Ubuntu:
		return oskind.Ubuntu
	case oskind.RHEL, "redhatenterpriselinux", "redhat":
		return oskind.RHEL
	case oskind.COS:
		return oskind.COS
	case oskind.AmazonLinux, "amzn", "amazon", "al2", "al2023":
		return oskind.AmazonLinux
	case oskind.OracleLinux:
		return oskind.OracleLinux
	case oskind.Talos:
		return oskind.Talos
	case oskind.SLES:
		return oskind.SLES
	case oskind.Rocky:
		return oskind.Rocky
	default:
		return ""
	}
}

// GPUNodeLabelsMissing reports whether measurements show NVIDIA GPU hardware
// on the agent's node while no node carries the nvidia.com/gpu.product label,
// which GPU Feature Discovery sets. That pairing means the GPU stack has not
// finished labeling the nodes, typically right after it was installed, so
// GPUNodeCount reads 0. It returns false when either signal was not collected.
func GPUNodeLabelsMissing(measurements []*measurement.Measurement) bool {
	var gpuPresent, labelsCollected bool
	gpuNodes := 0
	for _, m := range measurements {
		if m == nil {
			continue
		}
		if m.Type == measurement.TypeGPU {
			if st := m.GetSubtype(subtypeGPUHardware); st != nil {
				if v := st.Get(measurement.KeyGPUPresent); v != nil {
					b, ok := v.Any().(bool)
					gpuPresent = ok && b
				}
			}
		}
		if m.Type == measurement.TypeNodeTopology {
			// The collector writes an empty label subtype when it has no
			// Kubernetes client; a cluster always carries some labels.
			if st := m.GetSubtype(subtypeTopologyLabel); st != nil && (len(st.Data) > 0 || topology.HasLosslessReadings(st)) {
				labelsCollected = true
				gpuNodes = countGPUNodes(st)
			}
		}
	}
	return gpuPresent && labelsCollected && gpuNodes == 0
}
