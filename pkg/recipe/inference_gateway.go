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

package recipe

import (
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
)

// InferenceGatewayOverrideKey is the ComponentRef.Overrides key under which a
// component declared itself as the recipe's inference gateway before
// ComponentRef.InferenceGateway. It is deprecated and removed in v2.0.0; the
// validators still read it, over InferenceGateway's fields. The value is
// a mapping of gatewayClass (required), gateway (the Gateway object's name,
// default inference-gateway) and dataPlane (service-endpoints or
// gateway-address); pkg/validator/v1 parses it. Like every override it is
// merged into the component's values, so the chart sees it as a top-level key.
const InferenceGatewayOverrideKey = "inferenceGateway"

const (
	inferenceGatewayOverrideAnchor    = "overridesinferencegateway-on-a-componentref"
	inferenceGatewayOverrideRemovedIn = "v2.0.0"
)

// warnInferenceGatewayOverride warns once when an enabled ref declares its
// gateway through the deprecated InferenceGatewayOverrideKey.
func warnInferenceGatewayOverride(refs []ComponentRef) {
	for i := range refs {
		if _, legacy := refs[i].Overrides[InferenceGatewayOverrideKey]; legacy && refs[i].IsEnabled() {
			warnDeprecated(deprecation.Notice{
				Subject:     "overrides." + InferenceGatewayOverrideKey + " on a componentRef",
				Replacement: "the componentRef's inferenceGateway field, or the registry entry's",
				RemovedIn:   inferenceGatewayOverrideRemovedIn,
				Anchor:      inferenceGatewayOverrideAnchor,
			})
			return
		}
	}
}

// InferenceGatewayConfig declares a component as the recipe's inference
// gateway for the validators (the inference-gateway conformance check and the
// performance validator's gateway-epp mode). A registry entry declares it,
// and ApplyRegistryDefaults copies it onto the component's ComponentRef.
// Unlike the InferenceGatewayOverrideKey override it replaces, it is never
// rendered into the chart's values. pkg/validator/v1 checks the fields.
type InferenceGatewayConfig struct {
	// GatewayClass is the GatewayClass the gateway's Gateway uses.
	GatewayClass string `json:"gatewayClass,omitempty" yaml:"gatewayClass,omitempty"`

	// Gateway is the Gateway object's name; empty means inference-gateway.
	Gateway string `json:"gateway,omitempty" yaml:"gateway,omitempty"`

	// DataPlane is how the validators observe the data plane; empty means
	// InferenceGatewayDataPlaneServiceEndpoints.
	DataPlane InferenceGatewayDataPlane `json:"dataPlane,omitempty" yaml:"dataPlane,omitempty"`
}

// InferenceGatewayDataPlane names how the inference-gateway validators observe
// a gateway's data plane: through the EndpointSlices of the proxy Service named
// after the Gateway, or through the address in the Gateway's status, for a
// proxy that is not a Kubernetes workload.
type InferenceGatewayDataPlane string

const (
	InferenceGatewayDataPlaneServiceEndpoints InferenceGatewayDataPlane = "service-endpoints"
	InferenceGatewayDataPlaneGatewayAddress   InferenceGatewayDataPlane = "gateway-address"
)

// GetInferenceGatewayDataPlanes returns the InferenceGatewayDataPlane values
// the validators accept.
func GetInferenceGatewayDataPlanes() []string {
	return []string{
		string(InferenceGatewayDataPlaneServiceEndpoints),
		string(InferenceGatewayDataPlaneGatewayAddress),
	}
}

// clone returns a copy of c, or nil for a nil c.
func (c *InferenceGatewayConfig) clone() *InferenceGatewayConfig {
	if c == nil {
		return nil
	}
	out := *c
	return &out
}

// withDefaults returns a copy of c whose empty fields take the value of
// defaults, so a ref that sets only the Gateway's name keeps the registry's
// gatewayClass.
func (c *InferenceGatewayConfig) withDefaults(defaults *InferenceGatewayConfig) *InferenceGatewayConfig {
	if c == nil {
		return defaults.clone()
	}
	out := *c
	if defaults != nil {
		if out.GatewayClass == "" {
			out.GatewayClass = defaults.GatewayClass
		}
		if out.Gateway == "" {
			out.Gateway = defaults.Gateway
		}
		if out.DataPlane == "" {
			out.DataPlane = defaults.DataPlane
		}
	}
	return &out
}

// InferenceGatewayRefs returns a copy of the recipe's componentRefs for the
// inference-gateway validators, filled by FillInferenceGateways from the
// registry this recipe was loaded with. Without the fill the validators would
// skip a gateway a recipe written before componentRefs carried
// InferenceGateway names only by component, or find one whose deprecated
// override sets only some fields without the registry's class. A failure to
// read the registry is returned.
func (r *RecipeResult) InferenceGatewayRefs() ([]ComponentRef, error) {
	if r == nil {
		return nil, nil
	}
	warnInferenceGatewayOverride(r.ComponentRefs)
	registry, err := GetComponentRegistryFor(r.provider)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry to find the recipe's inference gateway")
	}
	return FillInferenceGateways(registry, r.ComponentRefs), nil
}

// FillInferenceGateways returns a copy of refs whose enabled declarations are
// completed from registry's entries of the same name, as recipe resolution
// completes them: a declaration takes the fields it leaves empty from its
// entry. When no enabled ref carries InferenceGateway, as with refs written
// before componentRefs carried it, each enabled ref takes its entry's whole
// declaration. No other field is filled: resolution already gave a Helm ref its
// registry namespace, and every check reads these refs. A nil registry fills
// nothing.
func FillInferenceGateways(registry *ComponentRegistry, refs []ComponentRef) []ComponentRef {
	out := make([]ComponentRef, len(refs))
	for i := range refs {
		out[i] = cloneComponentRef(refs[i])
	}
	undeclared := !carriesInferenceGateway(out)
	for i := range out {
		if !out[i].IsEnabled() {
			continue
		}
		cfg := registry.Get(out[i].Name)
		if cfg == nil || (out[i].InferenceGateway == nil && !undeclared) {
			continue
		}
		out[i].InferenceGateway = out[i].InferenceGateway.withDefaults(cfg.InferenceGateway)
	}
	return out
}

// carriesInferenceGateway reports whether an enabled ref carries
// InferenceGateway.
func carriesInferenceGateway(refs []ComponentRef) bool {
	for i := range refs {
		if refs[i].IsEnabled() && refs[i].InferenceGateway != nil {
			return true
		}
	}
	return false
}
