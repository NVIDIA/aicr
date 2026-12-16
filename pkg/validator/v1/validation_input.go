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

package v1

import (
	"slices"

	"aicr.run/pkg/recipe"
)

const (
	// KindValidationInput is the Kubernetes kind for ValidationInput resources.
	KindValidationInput = "ValidationInput"
)

// ValidationConfig defines validation phases and settings.
type ValidationConfig struct {
	// Readiness defines readiness validation phase settings.
	Readiness *ValidationPhase `json:"readiness,omitempty" yaml:"readiness,omitempty"`

	// Deployment defines deployment validation phase settings.
	Deployment *ValidationPhase `json:"deployment,omitempty" yaml:"deployment,omitempty"`

	// Performance defines performance validation phase settings.
	Performance *ValidationPhase `json:"performance,omitempty" yaml:"performance,omitempty"`

	// Conformance defines conformance validation phase settings.
	Conformance *ValidationPhase `json:"conformance,omitempty" yaml:"conformance,omitempty"`

	// Scale carries the recipe's scale opt-in (checks only).
	Scale *recipe.ScalePhase `json:"scale,omitempty" yaml:"scale,omitempty"`
}

// ValidationPhase represents a single validation phase configuration.
type ValidationPhase struct {
	// Timeout is the maximum duration for this phase (e.g., "10m").
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty"`

	// Constraints are phase-level constraints to evaluate.
	Constraints []recipe.Constraint `json:"constraints,omitempty" yaml:"constraints,omitempty"`

	// Checks are named validation checks to run in this phase.
	Checks []string `json:"checks,omitempty" yaml:"checks,omitempty"`

	// NodeSelection defines which nodes to include in validation.
	NodeSelection *NodeSelection `json:"nodeSelection,omitempty" yaml:"nodeSelection,omitempty"`

	// Infrastructure references a componentRef that provides validation infrastructure.
	// Example: "nccl-doctor" for performance testing.
	Infrastructure string `json:"infrastructure,omitempty" yaml:"infrastructure,omitempty"`
}

// NodeSelection defines node filtering for validation scope.
type NodeSelection struct {
	// Selector specifies label-based node selection.
	Selector map[string]string `json:"selector,omitempty" yaml:"selector,omitempty"`

	// MaxNodes limits the number of nodes to validate.
	MaxNodes int `json:"maxNodes,omitempty" yaml:"maxNodes,omitempty"`

	// ExcludeNodes lists node names to exclude from validation.
	ExcludeNodes []string `json:"excludeNodes,omitempty" yaml:"excludeNodes,omitempty"`
}

// ValidationInput is the complete validation input specification.
// Supports both standalone file usage (with full metadata) and embedded usage in CRs (metadata omitted).
//
// Standalone usage (validation.yaml):
//
//	apiVersion: validator.nvidia.com/v1alpha1
//	kind: ValidationInput
//	metadata:
//	  name: my-validation
//	  version: 1.0.0
//	config:
//	  readiness:
//	    timeout: 10m
//	componentRefs: [...]
//	criteria: {...}
//
// Embedded usage (in a CR):
//
//	spec:
//	  validation:
//	    config:
//	      readiness:
//	        timeout: 10m
//	    componentRefs: [...]
//	    criteria: {...}
type ValidationInput struct {
	PoolConfiguration *recipe.PoolConfiguration `json:"poolConfiguration,omitempty" yaml:"poolConfiguration,omitempty"`
	// APIVersion is the API version (optional, for standalone resource usage).
	APIVersion string `json:"apiVersion,omitempty" yaml:"apiVersion,omitempty"`

	// Kind is always "ValidationInput" (optional, for standalone resource usage).
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`

	// Metadata contains validation metadata (optional, for standalone resource usage).
	Metadata *ValidationMetadata `json:"metadata,omitempty" yaml:"metadata,omitempty"`

	// Config defines the validation phases configuration.
	Config ValidationConfig `json:"config" yaml:"config"`

	// ComponentRefs lists the components to validate (optional).
	ComponentRefs []recipe.ComponentRef `json:"componentRefs,omitempty" yaml:"componentRefs,omitempty"`

	// Criteria specifies the cluster characteristics (optional).
	Criteria recipe.Criteria `json:"criteria" yaml:"criteria,omitempty"`

	// Constraints are top-level readiness constraints evaluated before validation phases (optional).
	Constraints []recipe.Constraint `json:"constraints,omitempty" yaml:"constraints,omitempty"`

	// GPUAllocationPolicy is the recipe-resolved whole-GPU allocation policy
	// (see ResolveGPUAllocationPolicy and the GPUAllocationPolicy* constants).
	// Empty means unspecified: standalone runs without recipe context keep
	// capability-driven automatic selection (#1327).
	GPUAllocationPolicy string `json:"gpuAllocationPolicy,omitempty" yaml:"gpuAllocationPolicy,omitempty"`

	// InputVersion is the ValidationInputVersion of the caller that wrote
	// this input for the validator Jobs. Zero means a caller that predates
	// the field. validator.EnsureDataConfigMaps sets it, so a value in a
	// recipe or a hand-written input is overwritten.
	InputVersion int `json:"inputVersion,omitempty" yaml:"inputVersion,omitempty"`

	// Catalog holds what the caller derived from the selected recipe catalog
	// (see CatalogInputs). The validator sets it before the Jobs run, so a
	// value in a recipe or a hand-written input is overwritten.
	Catalog *CatalogInputs `json:"catalog,omitempty" yaml:"catalog,omitempty"`
}

// ValidationMetadata contains validation-level metadata.
type ValidationMetadata struct {
	// Name is a human-readable name for this validation.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`

	// Version is the version of this validation specification.
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
}

// NewValidationInput creates a new empty ValidationInput instance.
func NewValidationInput() *ValidationInput {
	return &ValidationInput{
		Config:        ValidationConfig{},
		ComponentRefs: []recipe.ComponentRef{},
		Criteria:      recipe.Criteria{},
		Constraints:   []recipe.Constraint{},
	}
}

// ToValidationInput converts RecipeResult to ValidationInput for use with validators.
// This extracts the validation-relevant fields (ValidationConfig, ComponentRefs, Criteria)
// and discards recipe-specific metadata (AppliedOverlays, DeploymentOrder, etc.).
// Returns nil if the input RecipeResult is nil.
//
// Populates optional APIVersion/Kind/Metadata fields to support standalone usage.
// When embedding in CRs, these fields can be omitted via omitempty tags.
//
// Legacy conversion: it leaves GPUAllocationPolicy empty (normalized to
// "unspecified" by GetGPUAllocationPolicy), so callers that feed the result
// directly to Validator.ValidatePhases bypass recipe policy resolution and
// validators keep capability-driven selection. Prefer
// ToValidationInputWithContext, which resolves the policy from the recipe's
// hydrated values (#1327).
func ToValidationInput(r *recipe.RecipeResult) *ValidationInput {
	if r == nil {
		return nil
	}

	validation := NewValidationInput()
	if r.Configuration != nil {
		validation.PoolConfiguration = r.Configuration.Pools
	}

	// Populate optional resource fields for standalone usage
	validation.APIVersion = CatalogAPIVersion
	validation.Kind = KindValidationInput
	if r.Metadata.Version != "" {
		validation.Metadata = &ValidationMetadata{
			Version: r.Metadata.Version,
		}
	}

	// Copy ValidationConfig if present
	if r.Validation != nil {
		validation.Config = ValidationConfig{
			Readiness:   convertValidationPhase(r.Validation.Readiness),
			Deployment:  convertValidationPhase(r.Validation.Deployment),
			Performance: convertValidationPhase(r.Validation.Performance),
			Conformance: convertValidationPhase(r.Validation.Conformance),
			Scale:       convertScalePhase(r.Validation.Scale),
		}
	}

	// Copy top-level Constraints
	validation.Constraints = r.Constraints

	// Copy ComponentRefs
	validation.ComponentRefs = r.ComponentRefs

	// Copy Criteria
	if r.Criteria != nil {
		validation.Criteria = *r.Criteria
	}

	return validation
}

// convertValidationPhase converts a recipe.ValidationPhase to v1.ValidationPhase.
func convertValidationPhase(phase *recipe.ValidationPhase) *ValidationPhase {
	if phase == nil {
		return nil
	}
	return &ValidationPhase{
		Timeout:        phase.Timeout,
		Constraints:    phase.Constraints,
		Checks:         phase.Checks,
		NodeSelection:  convertNodeSelection(phase.NodeSelection),
		Infrastructure: phase.Infrastructure,
	}
}

// convertScalePhase copies a recipe.ScalePhase so the input does not alias the recipe.
func convertScalePhase(phase *recipe.ScalePhase) *recipe.ScalePhase {
	if phase == nil {
		return nil
	}
	return &recipe.ScalePhase{Checks: slices.Clone(phase.Checks)}
}

// convertNodeSelection converts a recipe.NodeSelection to v1.NodeSelection.
func convertNodeSelection(ns *recipe.NodeSelection) *NodeSelection {
	if ns == nil {
		return nil
	}
	return &NodeSelection{
		Selector:     ns.Selector,
		MaxNodes:     ns.MaxNodes,
		ExcludeNodes: ns.ExcludeNodes,
	}
}

// GetComponentRefs returns the resolved recipe's component refs in a nil-safe
// way. Callers can invoke this on a nil *ValidationInput and receive nil rather
// than panicking — used by the validator deployer to resolve dependencyAffinity
// componentRefs to namespaces. When the input is nil, deployers fall back to
// the default (no podAffinity).
func (i *ValidationInput) GetComponentRefs() []recipe.ComponentRef {
	if i == nil {
		return nil
	}
	return i.ComponentRefs
}

// GetGPUAllocationPolicy returns the configured whole-GPU allocation policy
// in a nil-safe way, normalizing "no policy" (nil input or empty field —
// standalone runs, or inputs produced before the field existed) to
// GPUAllocationPolicyUnspecified so consumers can switch on one canonical
// value set.
func (i *ValidationInput) GetGPUAllocationPolicy() string {
	if i == nil || i.GPUAllocationPolicy == "" {
		return GPUAllocationPolicyUnspecified
	}
	return i.GPUAllocationPolicy
}
