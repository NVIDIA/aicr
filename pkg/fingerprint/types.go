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

// Dimension is a single fingerprint dimension. Forward-compatible with
// ADR-007 V2 extensions: signals[] and confidence are reserved for the
// follow-on per-signal provenance work and would be added as additional
// optional fields without a schema break.
type Dimension struct {
	// Value is the resolved dimension value, normalized to the
	// matching recipe.Criteria enum where applicable (e.g. "eks",
	// "h100", "ubuntu"). Empty string means the dimension was not
	// captured.
	Value string `json:"value" yaml:"value"`

	// Source names the collector signal that produced Value, for
	// audit and debugging (e.g. "k8s.node.provider"). Empty when the
	// dimension was not captured.
	Source string `json:"source,omitempty" yaml:"source,omitempty"`

	// Note carries a short audit hint when Value is empty for a
	// reason other than missing data — e.g. "multi-region" for a
	// region dimension that detected disagreeing labels across
	// nodes. The verifier surfaces this in its Markdown rendering so
	// "value not captured" and "value deliberately not collapsed"
	// stay distinguishable.
	Note string `json:"note,omitempty" yaml:"note,omitempty"`
}

// IntDimension is a fingerprint dimension whose resolved value is an
// integer (e.g., node count).
type IntDimension struct {
	// Value is the resolved integer value. Zero indicates the
	// dimension was not captured.
	Value int `json:"value" yaml:"value"`

	// Source names the collector signal that produced Value.
	Source string `json:"source,omitempty" yaml:"source,omitempty"`
}

// OSDimension extends Dimension with the raw OS version string. Value
// is the criteria-aligned OS kind (ubuntu, rhel, cos, amazonlinux,
// talos, ol, sles, rocky); Version carries the unmodified VERSION_ID from
// /etc/os-release for audit purposes (recipe.Criteria has no version
// field, so Version does not participate in Match).
type OSDimension struct {
	Value   string `json:"value" yaml:"value"`
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
	Source  string `json:"source,omitempty" yaml:"source,omitempty"`
}

// Fingerprint is the structured cluster identity at snapshot time. Per
// ADR-007 it is the input the verifier uses to confirm a recipe's
// criteria matched the cluster on which validate ran.
type Fingerprint struct {
	// Service is the Kubernetes service / cloud platform
	// (eks, gke, aks, oke, kind, lke, bcm, mk8s, mistral). Sourced from
	// k8s.node.provider (parsed from spec.providerID); mk8s additionally
	// requires a Nebius managed node-group label, and mistral a Metal3
	// provider with a non-empty mistralcompute.ai/node-pool label.
	Service Dimension `json:"service" yaml:"service"`

	// Accelerator is the recipe-supported GPU SKU used for criteria
	// matching (h100, h200, gb10, gb200, gb300, b200, b300, a100, l4, l40,
	// l40s, rtx-pro-6000). It is intentionally limited to the pkg/recipe
	// accelerator enum: a GPU that AICR does not have recipe coverage for
	// is left empty here (see GPUModel for the descriptive identity).
	// Sourced from the GFD nvidia.com/gpu.product label or the PCI device ID.
	Accelerator Dimension `json:"accelerator" yaml:"accelerator"`

	// GPUModel is the descriptive accelerator SKU detected on the node
	// (e.g. "l40s", "t4", "a800"), independent of whether AICR supports it
	// for recipe matching. It is informational only — Match and ToCriteria
	// never read it — and exists so the snapshot records the real hardware
	// even for SKUs outside the Accelerator enum. Sourced from the PCI
	// device ID via the GPU "hardware" subtype.
	GPUModel Dimension `json:"gpuModel" yaml:"gpuModel,omitempty"`

	// OS is the worker node operating system, with the raw
	// VERSION_ID retained for audit. Sourced from
	// os.release.{ID,VERSION_ID}.
	OS OSDimension `json:"os" yaml:"os"`

	// K8sVersion is the Kubernetes server version with the leading
	// "v" stripped (e.g., "1.33.4"). Sourced from k8s.server.version.
	K8sVersion Dimension `json:"k8sVersion" yaml:"k8sVersion"`

	// Region is the cluster region (e.g., "us-west-2"). Sourced from
	// the topology.kubernetes.io/region node label aggregated by the
	// topology collector. Omitted when the cluster has no consistent
	// region label or spans multiple regions.
	Region Dimension `json:"region" yaml:"region,omitempty"`

	// NodeCount is the total number of cluster nodes including
	// control-plane and worker nodes. Sourced from
	// nodeTopology.summary.node-count. For "how many GPU workers"
	// see GPUNodeCount.
	NodeCount IntDimension `json:"nodeCount" yaml:"nodeCount"`

	// GPUNodeCount is the number of nodes carrying the GPU operator's
	// nvidia.com/gpu.product label (the canonical "this node has a
	// GPU" signal). Zero on clusters without the GPU operator
	// installed. Sourced from the topology label subtype.
	GPUNodeCount IntDimension `json:"gpuNodeCount" yaml:"gpuNodeCount"`
}

// DimensionMatch is the per-dimension outcome of Match.
//
// "unknown" means the criteria specifies a value but the fingerprint
// could not determine it. Two unlike cases share it: intent and platform
// are recipe-author choices no measurement can yield, so they are unknown
// on every result that names them, while a dimension such as accelerator
// is unknown only when it should have resolved and did not.
// MatchResult.UnverifiedDimensions separates the second from the first.
// "not-inferable" means the criteria specifies an opt-in-only value
// (recipe.CriteriaRegistry.IsOptInOnly) that no measurement can ever
// yield, so the fingerprint's captured value is recorded but cannot
// contradict it. Neither counts as a contradiction in the overall
// MatchResult.Matched flag; both surface in PerDimension for review.
type DimensionMatch string

const (
	DimensionMatched      DimensionMatch = "matched"
	DimensionMismatched   DimensionMatch = "mismatched"
	DimensionUnknown      DimensionMatch = "unknown"
	DimensionNotInferable DimensionMatch = "not-inferable"
)

// DimensionName is a typed criteria dimension key.
type DimensionName string

// DimensionName enumerated values — the criteria dimensions
// Fingerprint.Match compares. Order here defines the order
// MatchResult.PerDimension entries are emitted.
const (
	DimensionService     DimensionName = "service"
	DimensionAccelerator DimensionName = "accelerator"
	DimensionOS          DimensionName = "os"
	DimensionIntent      DimensionName = "intent"
	DimensionPlatform    DimensionName = "platform"
	DimensionNodes       DimensionName = "nodes"
)

// DimensionDiff is a single criteria dimension's comparison outcome.
type DimensionDiff struct {
	// Dimension is the typed dimension name (service, accelerator,
	// etc.). Lets consumers filter or look up by name without magic
	// strings.
	Dimension DimensionName `json:"dimension" yaml:"dimension"`

	// RecipeRequires is the criteria value the recipe declares, or
	// empty / "any" when the recipe is generic in this dimension.
	RecipeRequires string `json:"recipeRequires,omitempty" yaml:"recipeRequires,omitempty"`

	// FingerprintProvides is the value the fingerprint resolved for
	// this dimension. Empty when the dimension was not captured.
	FingerprintProvides string `json:"fingerprintProvides,omitempty" yaml:"fingerprintProvides,omitempty"`

	// Match is the comparison outcome.
	Match DimensionMatch `json:"match" yaml:"match"`
}

// MatchResult is the structured outcome of Fingerprint.Match.
//
// Matched is true when no dimension is Mismatched. Unknown and
// not-inferable dimensions (criteria.intent / criteria.platform when
// the fingerprint does not capture them; an opt-in-only service such as
// generic) do not flip Matched to false: they surface in PerDimension
// for the maintainer to evaluate, but the fingerprint cannot disprove a
// match it does not capture or that no measurement can produce.
//
// PerDimension is an ordered slice so iteration is deterministic and
// serialization is stable. Use Find for lookup by name.
type MatchResult struct {
	Matched      bool            `json:"matched" yaml:"matched"`
	PerDimension []DimensionDiff `json:"perDimension" yaml:"perDimension"`
}

// unmeasurableDimensions are the criteria dimensions no measurement can ever
// yield: they are recipe-author choices, not cluster state. MatchWith records
// them as unknown whenever the recipe names a value, which every leaf recipe
// does for intent — so "some dimension is unknown" is true of nearly every
// result and distinguishes nothing on its own.
//
// Kept beside MatchWith's fingerprintCaptured=false arguments for those same
// dimensions; TestUnmeasurableDimensionsMatchMatchWith fails if the two drift.
var unmeasurableDimensions = map[DimensionName]struct{}{
	DimensionIntent:   {},
	DimensionPlatform: {},
}

// UnverifiedDimensions names the dimensions that went unverified in a way
// worth acting on: recorded unknown, and not one of the dimensions nothing
// could have measured. It is empty for a result whose only unknowns are
// structural.
//
// This is the distinction DimensionUnknown does not draw by itself. Consumers
// that key on it would otherwise re-derive the exclusion from the dimension
// names, putting knowledge that belongs here into each of them. Reporting that
// a dimension was not verified is the use; see issue #4381 for why the
// classification itself is unchanged.
func (r MatchResult) UnverifiedDimensions() []DimensionName {
	var names []DimensionName
	for _, d := range r.PerDimension {
		if d.Match != DimensionUnknown {
			continue
		}
		if _, structural := unmeasurableDimensions[d.Dimension]; structural {
			continue
		}
		names = append(names, d.Dimension)
	}
	return names
}

// Find returns the diff for the named dimension. The second return is
// false when no entry exists for that dimension (impossible today;
// future evolutions might add or omit dimensions).
func (r MatchResult) Find(name DimensionName) (DimensionDiff, bool) {
	for _, d := range r.PerDimension {
		if d.Dimension == name {
			return d, true
		}
	}
	return DimensionDiff{}, false
}
