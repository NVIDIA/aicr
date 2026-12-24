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
	"context"
	"fmt"
	"log/slog"
	"strings"

	"aicr.run/pkg/allocpolicy"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// GPU allocation policy values (#1327). The policy names the mechanism whole
// GPUs are requested through — configuration selects it, cluster inspection
// verifies it, and a mismatch fails closed. Backend and request syntax are
// deliberately distinct in the names: after KEP-5004 an extended-resource
// request can be served by either backend, so "extended-resource" alone would
// be ambiguous.
const (
	// GPUAllocationPolicyUnspecified means the ValidationInput carries no
	// resolved policy (standalone Go validator inputs without recipe
	// context, or inputs produced by pre-policy AICR versions): validators
	// keep their capability-driven automatic selection and verify nothing.
	GPUAllocationPolicyUnspecified = "unspecified"

	// GPUAllocationPolicyDevicePluginExtendedResource is the production
	// default: whole GPUs via the device plugin, requested as the
	// nvidia.com/gpu extended resource.
	GPUAllocationPolicyDevicePluginExtendedResource = "device-plugin-extended-resource"

	// GPUAllocationPolicyDRAResourceClaim is the explicit recipe-level
	// opt-in: whole GPUs via DRA, requested through gpu.nvidia.com
	// ResourceClaims.
	GPUAllocationPolicyDRAResourceClaim = "dra-resource-claim"

	// GPUAllocationPolicyDRAExtendedResource is RESERVED for KEP-5004
	// (DRAExtendedResource): a nvidia.com/gpu extended-resource request
	// served by a DRA backend. Declared so the enum is complete, but never
	// produced by resolution today — AICR does not yet validate that path.
	GPUAllocationPolicyDRAExtendedResource = "dra-extended-resource"
)

// Component names and hydrated-value paths the policy resolution reads.
// The vocabulary is owned by the canonical descriptor (pkg/allocpolicy) —
// these are aliases, not a second copy, so a descriptor expansion cannot
// silently diverge from what resolution reads (ADR-015 GKE amendment).
const (
	draDriverGPUComponentName    = allocpolicy.ComponentDRADriver
	draDriverGPUOCPComponentName = allocpolicy.ComponentDRADriverOCP
	gpuOperatorComponentName     = allocpolicy.ComponentGPUOperator
	gpuOperatorOCPComponentName  = allocpolicy.ComponentGPUOperatorOCP

	valuePathGPUsEnabled         = allocpolicy.PathDRAGPUsEnabled
	valuePathGPUsEnabledOverride = allocpolicy.PathDRAGPUsEnabledOverride
	valuePathDevicePluginEnabled = allocpolicy.PathDevicePluginEnabled
	// valuePathComputeDomainsEnabled is the DRA driver's ComputeDomain/IMEX
	// toggle. Not a policy input — pinned true in every allocation policy
	// (load-bearing for GB200/MNNVL); the catalog sweep guards the pin. It
	// is deliberately NOT a descriptor selector path.
	valuePathComputeDomainsEnabled = "resources.computeDomains.enabled"
)

// ResolveGPUAllocationPolicy resolves the whole-GPU allocation policy from
// the recipe's fully HYDRATED component values (base values + platform values
// files + overlays + mixins, via GetValuesForComponentWithContext — inline
// ComponentRef.Overrides alone would miss values-file content). The contract
// (issue #1327):
//
//	nvidia-dra-driver-gpu resources.gpus.enabled is THE switch:
//	  true  → dra-resource-claim
//	  false → device-plugin-extended-resource
//	Component absent or disabled → device-plugin-extended-resource
//	(no full-GPU DRA is possible without the driver).
//
// The device-plugin advertiser is read from an enabled gpu-operator OR
// gpu-operator-ocp componentRef (OCP recipes disable the former and carry the
// latter); if both are enabled then ErrCodeInvalidRequest (#1685) — two GPU
// operators collide at the operand level regardless of allocation policy,
// and failing closed beats silently preferring one (a divergent
// devicePlugin.enabled across the two would otherwise slip through).
//
// When NEITHER is present and enabled, there is
// no device-plugin advertiser at all — INFERRING an externally managed
// advertiser from that absence is an explicit #1327 non-goal. An advertiser
// declared explicitly via metadata.selectedProfile.advertiser: external
// (ADR-015 GKE amendment) IS supported and handled by the external-advertiser
// branch below.
//
// Validity gates (ErrCodeInvalidRequest, fail closed at resolution time):
//
//   - an ENABLED gpu-operator and an ENABLED gpu-operator-ocp causes
//     automatic rejection. Both GPU operators enabled: reject (#1685) — two
//     operators collide at the operand level.
//
//   - an ENABLED nvidia-dra-driver-gpu component with resources.gpus.enabled
//     ABSENT: the chart's declared default (true) would diverge from any
//     silent resolution — the switch must be explicitly true or false.
//
//   - gpus.enabled=true with gpuResourcesEnabledOverride=false: the upstream
//     chart install guard rejects this combination.
//
//   - no whole-GPU advertiser: gpus.enabled explicitly false (or the DRA
//     component absent/disabled) AND no usable device-plugin advertiser
//     (devicePlugin.enabled=false, or no enabled GPU operator component).
//
//   - gpus.enabled=true with devicePlugin.enabled=true: dual advertisement —
//     both mechanisms advertising whole GPUs on the same nodes risks GPU
//     over-admission; exactly one advertiser is required. (Transitional
//     warning until the production-default flip; an error since.)
//
//   - gpus.enabled=false with gpuResourcesEnabledOverride=true: the inert
//     waiver disarms the chart-guard tripwire that protects the
//     device-plugin default. (Transitional warning until the
//     production-default flip; an error since.)
//
// A nil RecipeResult (no recipe context) resolves to
// GPUAllocationPolicyUnspecified. When the DRA component is ENABLED,
// resources.gpus.enabled must be explicitly present and boolean — the
// upstream chart's declared default is true, so silently resolving an absent
// switch would diverge from what Helm deploys; absence is
// ErrCodeInvalidRequest (stock recipes always pin it via the component
// values). An absent gpuResourcesEnabledOverride is false (matches the chart
// default) and, on an enabled operator component, an absent
// devicePlugin.enabled is true (the upstream chart default, pinned
// explicitly in AICR's component values). A value present at one of the
// three paths with a non-boolean type is a configuration error.
func ResolveGPUAllocationPolicy(parent context.Context, r *recipe.RecipeResult) (string, error) {
	if r == nil {
		return GPUAllocationPolicyUnspecified, nil
	}

	// Validate the advertiser vocabulary up front: typed Go callers can hand
	// the resolver a RecipeResult that never passed artifact decoding (where
	// the vocabulary gate otherwise lives), and only the exact "external"
	// string reaches the declared-advertiser branch below — an unknown
	// non-empty advertiser ("External", "csp") must fail closed here, not
	// fall through and resolve as an ordinary undeclared recipe (ADR-015).
	if r.Metadata.SelectedProfile != nil {
		if err := allocpolicy.ValidateAdvertiser(r.Metadata.SelectedProfile.Advertiser); err != nil {
			return "", err
		}
	}

	// Hydration reads through the recipe's DataProvider (embedded data or a
	// --data directory); bound it so a hung backing store cannot stall the
	// caller indefinitely.
	ctx, cancel := context.WithTimeout(parent, defaults.FileReadTimeout)
	defer cancel()

	gpusEnabled := false
	overrideWaiver := false
	draRef := enabledComponentRef(r, draDriverGPUComponentName)
	if ocpRef := enabledComponentRef(r, draDriverGPUOCPComponentName); ocpRef != nil {
		if draRef != nil {
			slog.Warn("both nvidia-dra-driver-gpu and nvidia-dra-driver-gpu-ocp are enabled in the recipe; resolving resources.gpus.enabled from nvidia-dra-driver-gpu",
				"preferred", draDriverGPUComponentName, "ignored", draDriverGPUOCPComponentName)
		} else {
			draRef = ocpRef
		}
	}
	if draRef != nil {
		values, err := r.GetValuesForComponentWithContext(ctx, draRef.Name)
		if err != nil {
			return "", err
		}
		var gpusEnabledSet bool
		gpusEnabled, gpusEnabledSet, err = lookupBoolValueFound(values, draRef.Name, valuePathGPUsEnabled)
		if err != nil {
			return "", err
		}
		if !gpusEnabledSet {
			// The upstream chart's DECLARED default is gpus.enabled=true, so
			// silently resolving an absent switch to device-plugin would
			// diverge from what Helm deploys (chart-guard failure without
			// the waiver, or dual advertisement with it). Configuration
			// selection must match rendered deployment intent — require the
			// explicit pin. Stock recipes always carry it via the component
			// values; only custom/SDK values files can omit it.
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"invalid GPU allocation configuration: component %q is enabled but %q is not set — the upstream chart's declared default (true) would diverge from the resolved allocation policy at deploy time; pin the value explicitly in the recipe (issue #1327)",
				draRef.Name, valuePathGPUsEnabled))
		}
		overrideWaiver, err = lookupBoolValue(values, draRef.Name, valuePathGPUsEnabledOverride, false)
		if err != nil {
			return "", err
		}
	}

	// The device-plugin advertiser comes from an ENABLED GPU operator
	// component — gpu-operator, or gpu-operator-ocp on OpenShift recipes
	// (which disable gpu-operator). No enabled operator component means no
	// device-plugin advertiser: INFERRING an external advertiser from that
	// absence is an explicit #1327 non-goal (a DECLARED advertiser:
	// external takes the dedicated branch below instead), so
	// devicePluginEnabled stays false and the row-6 gate below fails
	// closed when DRA is not the configured mechanism either.
	devicePluginEnabled := false
	// operatorName feeds diagnostics: on OpenShift recipes the advertiser is
	// gpu-operator-ocp, and error guidance must name the component actually
	// carrying devicePlugin.enabled.
	operatorName := gpuOperatorComponentName
	// A declared external advertiser takes the dedicated branch below.
	// The #1685 rejection above guarantees at most one operator component
	// is enabled by the time either path reads devicePlugin.enabled.
	externalAdvertiser := r.Metadata.SelectedProfile != nil &&
		r.Metadata.SelectedProfile.Advertiser == allocpolicy.AdvertiserExternal
	opRef := enabledComponentRef(r, gpuOperatorComponentName)
	ocpRef := enabledComponentRef(r, gpuOperatorOCPComponentName)
	if ocpRef != nil {
		if opRef != nil {
			// Both GPU operators enabled: reject (#1685) — two operators collide at the operand level.
			return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"invalid GPU allocation configuration: components %q and %q are both enabled — two GPU operators collide at the operand level; enable exactly one (OpenShift recipes disable %q and carry %q) (issue #1685)",
				gpuOperatorComponentName, gpuOperatorOCPComponentName,
				gpuOperatorComponentName, gpuOperatorOCPComponentName))
		}
		opRef = ocpRef
		operatorName = gpuOperatorOCPComponentName
	}
	if opRef != nil {
		values, err := r.GetValuesForComponentWithContext(ctx, opRef.Name)
		if err != nil {
			return "", err
		}
		// Key absent → true: the upstream chart default (pinned explicitly
		// in AICR's component values).
		devicePluginEnabled, err = lookupBoolValue(values, opRef.Name, valuePathDevicePluginEnabled, true)
		if err != nil {
			return "", err
		}
	}

	// A declared external advertiser (ADR-015 GKE amendment) counts as THE
	// advertiser in the exactly-one invariant. The dual-advertisement gates
	// extend to it through the shared tuple evaluator, fail closed; the
	// resolved policy value is unchanged — the external plugin still
	// provides nvidia.com/gpu through a device plugin, and the policy enum
	// names the request mechanism, not provider ownership. Never inferred:
	// only metadata.selectedProfile.advertiser produces this branch.
	if externalAdvertiser {
		// Under a declared external advertiser EVERY enabled operator
		// component is a potential second advertiser, so the reading is
		// the devicePlugin.enabled of any enabled operator component. The
		// #1685 reject above guarantees at most one operator component is
		// enabled here, so devicePluginEnabled — read from the surviving
		// opRef above — already carries the aggregation the pre-#1685
		// code performed across both components.
		externalDevicePluginEnabled := devicePluginEnabled

		observation := allocpolicy.Observation{
			Advertiser:          allocpolicy.AdvertiserExternal,
			DevicePluginEnabled: &externalDevicePluginEnabled,
			DRAGPUsEnabled:      &gpusEnabled,
		}
		if draRef != nil {
			observation.DRAGPUsEnabledOverride = &overrideWaiver
		}
		if err := allocpolicy.CheckCoherence(observation); err != nil {
			return "", err
		}
		return GPUAllocationPolicyDevicePluginExtendedResource, nil
	}

	// Verdicts (chart guard, dual advertisement, no advertiser, inert
	// waiver) come from the single shared #1327 tuple evaluator, so the
	// hydrating artifact gate (pkg/recipe checkAdvertiserCoherence) and
	// this resolver apply the same #1327 tuple verdicts — an artifact the
	// gate emits passes the same tuple rows this resolver accepts
	// (ADR-015 gate/resolver symmetry over the shared tuple rows; the
	// #1685 dual-operator rejection above is resolver-side only and not
	// mirrored at the gate). Only the policy SELECTION below stays here.
	observation := allocpolicy.Observation{
		DevicePluginEnabled:  &devicePluginEnabled,
		GPUOperatorComponent: operatorName,
	}
	if draRef != nil {
		observation.DRAGPUsEnabled = &gpusEnabled
		observation.DRAGPUsEnabledOverride = &overrideWaiver
	}
	if err := allocpolicy.CheckCoherence(observation); err != nil {
		return "", err
	}
	if gpusEnabled {
		return GPUAllocationPolicyDRAResourceClaim, nil
	}
	return GPUAllocationPolicyDevicePluginExtendedResource, nil
}

// ToValidationInputWithContext converts a RecipeResult to a ValidationInput
// like ToValidationInput, and additionally resolves GPUAllocationPolicy from
// the recipe's hydrated component values (see ResolveGPUAllocationPolicy), and
// completes the components' inference gateway declarations from the recipe's
// registry (recipe.InferenceGatewayRefs), which it reads for every recipe.
// Returns (nil, nil) for a nil RecipeResult; returns ErrCodeInvalidRequest
// when the recipe's allocation configuration is invalid (fail closed at
// conversion time, before any validator Job is deployed), and the registry's
// load error when it cannot be read.
func ToValidationInputWithContext(ctx context.Context, r *recipe.RecipeResult) (*ValidationInput, error) {
	validation := ToValidationInput(r)
	if validation == nil {
		return nil, nil //nolint:nilnil // mirrors ToValidationInput's nil-in/nil-out contract
	}
	if err := CheckPoolValidationSupported(ctx, r.ComponentRefs, r.Configuration); err != nil {
		return nil, err
	}
	if err := r.ValidateArtifactLock(ctx, r.ComponentRefs, nil, nil); err != nil {
		return nil, err
	}
	refs, err := r.InferenceGatewayRefs()
	if err != nil {
		return nil, err
	}
	validation.ComponentRefs = refs
	policy, err := ResolveGPUAllocationPolicy(ctx, r)
	if err != nil {
		return nil, err
	}
	validation.GPUAllocationPolicy = policy
	return validation, nil
}

// enabledComponentRef returns the recipe's componentRef for name when it is
// present AND enabled (Overrides.enabled != false), nil otherwise. A disabled
// component contributes nothing to policy resolution — it will not be
// deployed, so its values cannot select an allocation mechanism.
func enabledComponentRef(r *recipe.RecipeResult, name string) *recipe.ComponentRef {
	ref := r.GetComponentRef(name)
	if ref == nil || !ref.IsEnabled() {
		return nil
	}
	return ref
}

// lookupBoolValue walks a dot-separated path through hydrated component
// values and returns the boolean at the leaf, or fallback when any path
// segment is absent. A segment that is present but not descendable, or a leaf
// that is present but not a boolean, is a configuration error
// (ErrCodeInvalidRequest, fail closed): a malformed allocation-policy value
// must not silently resolve to a default.
func lookupBoolValue(values map[string]any, component, path string, fallback bool) (bool, error) {
	v, found, err := lookupBoolValueFound(values, component, path)
	if err != nil {
		return false, err
	}
	if !found {
		return fallback, nil
	}
	return v, nil
}

// lookupBoolValueFound is lookupBoolValue's presence-aware core: found
// reports whether the leaf exists, so callers can distinguish an explicit
// value from chart-default inheritance — the DRA switch REQUIRES an explicit
// value because the chart's declared default (gpus.enabled=true) diverges
// from any silent resolution default (see ResolveGPUAllocationPolicy).
func lookupBoolValueFound(values map[string]any, component, path string) (val, found bool, err error) {
	parts := strings.Split(path, ".")
	var current any = values
	for i, part := range parts {
		m, ok := current.(map[string]any)
		if !ok {
			return false, false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"component %q value %q: segment %q is not a map — cannot resolve the GPU allocation policy from a malformed value",
				component, path, strings.Join(parts[:i], ".")))
		}
		v, exists := m[part]
		if !exists || v == nil {
			// Explicit YAML null (a common "empty this map" idiom) is
			// treated exactly like an absent key — `devicePlugin: null`
			// and `devicePlugin: {}` must not diverge (the latter falls
			// through to the absent-leaf path). Malformed non-null,
			// non-map, non-bool values still fail closed below.
			return false, false, nil
		}
		current = v
	}
	b, ok := current.(bool)
	if !ok {
		return false, false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q value %q must be a boolean, got %T — cannot resolve the GPU allocation policy from a malformed value",
			component, path, current))
	}
	return b, true, nil
}
