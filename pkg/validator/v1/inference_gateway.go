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
	"fmt"
	"sort"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Keys of an inference gateway declaration, as recipe.InferenceGatewayConfig
// fields and in the deprecated recipe.InferenceGatewayOverrideKey mapping.
const (
	inferenceGatewayClassField     = "gatewayClass"
	inferenceGatewayNameField      = "gateway"
	inferenceGatewayDataPlaneField = "dataPlane"
)

// DefaultInferenceGatewayName is the Gateway object name a profile uses when
// its declaration sets none; the AICR-shipped agentgateway manifest creates a
// Gateway of this name.
const DefaultInferenceGatewayName = "inference-gateway"

// GatewayDataPlaneProbe names how the inference-gateway validators confirm a
// gateway's data plane is serving. A controller that provisions a Service for
// its proxy is observed through that Service's EndpointSlices. A data plane
// that is not a Kubernetes workload (a hardware or DPU-hosted proxy) carries
// its address in the Gateway object and is observed there.
type GatewayDataPlaneProbe string

const (
	GatewayProbeServiceEndpoints = GatewayDataPlaneProbe(recipe.InferenceGatewayDataPlaneServiceEndpoints)
	GatewayProbeGatewayAddress   = GatewayDataPlaneProbe(recipe.InferenceGatewayDataPlaneGatewayAddress)
)

// InferenceGatewayProfile is what the inference-gateway conformance check
// and the performance validator's gateway-epp mode read instead of literals. Namespace is the resolved componentRef's
// namespace, hydrated from the registry at recipe resolution, or the built-in
// default when the ref carries none.
type InferenceGatewayProfile struct {
	Component    string
	GatewayClass string
	GatewayName  string
	Namespace    string
	Probe        GatewayDataPlaneProbe
}

// defaultInferenceGatewayProfile is the profile of the inference gateway AICR
// ships, for validators that run without a recipe. With a recipe, a gateway is
// found by its declaration (recipe.InferenceGatewayConfig), which the registry
// supplies.
var defaultInferenceGatewayProfile = InferenceGatewayProfile{
	Component:    "agentgateway",
	GatewayClass: "agentgateway",
	GatewayName:  DefaultInferenceGatewayName,
	Namespace:    "agentgateway-system",
	Probe:        GatewayProbeServiceEndpoints,
}

// gatewayControlPlaneNameMarkers identify control-plane components (controller
// manager, webhook, metrics) that a gateway implementation deploys under the
// Gateway's name prefix; they are not the data-plane proxy and must not be
// counted as one.
var gatewayControlPlaneNameMarkers = []string{"controller-manager", "webhook", "metrics"}

// DefaultInferenceGatewayProfile is the profile a validator falls back to when
// it runs without a recipe: the AICR-shipped agentgateway in its registry
// namespace, which is what every validator assumed before profiles existed.
func DefaultInferenceGatewayProfile() InferenceGatewayProfile {
	return defaultInferenceGatewayProfile
}

// IsProxyName reports whether name is the Gateway's data-plane proxy Service
// or EndpointSlice: the Gateway's own name, or that name with a "-" suffix
// that does not mark a control-plane component. The match is exact-or-prefix
// rather than substring because the Gateway name is whatever the recipe
// chose, and a short name would otherwise claim unrelated objects in the
// namespace; the markers are matched on the suffix alone so a Gateway whose
// own name carries one (metrics-gateway) still matches its proxy. The
// conformance check and the performance validator share this predicate so
// readiness, exposure and the benchmark target agree on which Service is the
// proxy.
func (p InferenceGatewayProfile) IsProxyName(name string) bool {
	if p.GatewayName == "" || name == "" {
		return false
	}
	if name == p.GatewayName {
		return true
	}
	suffix, suffixed := strings.CutPrefix(name, p.GatewayName+"-")
	if !suffixed {
		return false
	}
	for _, marker := range gatewayControlPlaneNameMarkers {
		if strings.Contains(suffix, marker) {
			return false
		}
	}
	return true
}

// applyInferenceGatewayField sets the profile field a declaration key names,
// rejecting an unknown key or data-plane probe. path names the declaration in
// errors.
func applyInferenceGatewayField(profile *InferenceGatewayProfile, component, path, key, value string) error {
	switch key {
	case inferenceGatewayClassField:
		profile.GatewayClass = value
	case inferenceGatewayNameField:
		profile.GatewayName = value
	case inferenceGatewayDataPlaneField:
		probe := GatewayDataPlaneProbe(value)
		if probe != GatewayProbeServiceEndpoints && probe != GatewayProbeGatewayAddress {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %s.%s %q is not one of %q, %q",
					component, path, key, value, GatewayProbeServiceEndpoints, GatewayProbeGatewayAddress))
		}
		profile.Probe = probe
	default:
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q: unknown %s key %q", component, path, key))
	}
	return nil
}

// overrideKeyNormalizer folds the spellings a near miss of the override key
// takes: case, dashes and underscores.
var overrideKeyNormalizer = strings.NewReplacer("-", "", "_", "")

// ResolveInputInferenceGatewayProfile resolves the inference gateway of a
// validation input. Through v1.x an enabled agentgateway ref is read as
// declaring the default profile, as v1.5 recognized it by name, when the input
// predates InferenceGatewayInputVersion or no enabled ref carries
// recipe.InferenceGatewayConfig: a standalone catalog copied before the registry
// declaration, or an input built without the registry fill. A deprecated
// override does not count, so a component declared only by one is a second
// gateway beside agentgateway, as in v1.5. Nil-safe: a nil input reports not
// found.
func ResolveInputInferenceGatewayProfile(in *ValidationInput) (InferenceGatewayProfile, bool, error) {
	if in == nil {
		return InferenceGatewayProfile{}, false, nil
	}
	if in.InputVersion >= InferenceGatewayInputVersion && carriesInferenceGatewayConfig(in.ComponentRefs) {
		return ResolveInferenceGatewayProfile(in.ComponentRefs)
	}
	refs := make([]recipe.ComponentRef, len(in.ComponentRefs))
	copy(refs, in.ComponentRefs)
	for i := range refs {
		if refs[i].Name != defaultInferenceGatewayProfile.Component || refs[i].InferenceGateway != nil {
			continue
		}
		refs[i].InferenceGateway = &recipe.InferenceGatewayConfig{GatewayClass: defaultInferenceGatewayProfile.GatewayClass}
	}
	return ResolveInferenceGatewayProfile(refs)
}

// OlderImageResolvesAnotherInferenceGateway reports whether an image that
// predates InferenceGatewayInputVersion would resolve a different inference
// gateway for in than this one does. Such an image reads neither
// recipe.InferenceGatewayConfig nor the input version, only agentgateway by
// name and the deprecated override, so its verdict on a gateway in declares
// through the typed field is about another Gateway. in is read as the Jobs read
// it, at ValidationInputVersion, whatever version it carries. Both readings
// failing counts as alike: either image's verdict is then a failure. Nil-safe.
func OlderImageResolvesAnotherInferenceGateway(in *ValidationInput) bool {
	if in == nil {
		return false
	}
	current := *in
	current.InputVersion = ValidationInputVersion
	profile, found, err := ResolveInputInferenceGatewayProfile(&current)
	older := &ValidationInput{InputVersion: InferenceGatewayInputVersion - 1,
		ComponentRefs: make([]recipe.ComponentRef, len(in.ComponentRefs))}
	for i := range in.ComponentRefs {
		older.ComponentRefs[i] = in.ComponentRefs[i]
		older.ComponentRefs[i].InferenceGateway = nil
	}
	olderProfile, olderFound, olderErr := ResolveInputInferenceGatewayProfile(older)
	return found != olderFound || profile != olderProfile || (err == nil) != (olderErr == nil)
}

// carriesInferenceGatewayConfig reports whether an enabled ref carries
// recipe.InferenceGatewayConfig.
func carriesInferenceGatewayConfig(refs []recipe.ComponentRef) bool {
	for i := range refs {
		if refs[i].IsEnabled() && refs[i].InferenceGateway != nil {
			return true
		}
	}
	return false
}

// ResolveInferenceGatewayProfile finds the one enabled component among refs
// that is an inference gateway: its componentRef carries InferenceGateway, or
// the deprecated recipe.InferenceGatewayOverrideKey override, whose fields
// apply over InferenceGateway's. found is false when no component is an
// inference gateway, which is the capability-gated skip. More than one
// enabled gateway is an error: routes and the performance validator need a
// single Gateway to attach to. A malformed declaration is an error, not a
// fallback: the recipe claims a gateway it cannot describe.
func ResolveInferenceGatewayProfile(refs []recipe.ComponentRef) (profile InferenceGatewayProfile, found bool, err error) {
	var declared []InferenceGatewayProfile
	for i := range refs {
		ref := &refs[i]
		if !ref.IsEnabled() {
			continue
		}
		p, isGateway, refErr := inferenceGatewayProfileFromRef(ref)
		if refErr != nil {
			return InferenceGatewayProfile{}, false, refErr
		}
		if isGateway {
			declared = append(declared, p)
		}
	}
	switch len(declared) {
	case 0:
		return InferenceGatewayProfile{}, false, nil
	case 1:
		return declared[0], true, nil
	default:
		names := make([]string, 0, len(declared))
		for _, p := range declared {
			names = append(names, p.Component)
		}
		sort.Strings(names)
		return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe enables more than one inference gateway component [%s]; exactly one may be enabled",
				strings.Join(names, ", ")))
	}
}

func inferenceGatewayProfileFromRef(ref *recipe.ComponentRef) (InferenceGatewayProfile, bool, error) {
	raw, legacy := ref.Overrides[recipe.InferenceGatewayOverrideKey]
	if !legacy {
		// A near miss (case, dashes or underscores) would otherwise pass
		// silently as an ordinary chart value, and the component would not be
		// a gateway. Keys are visited in order so the error names the same
		// key on every run.
		for _, key := range sortedKeys(ref.Overrides) {
			if key != recipe.InferenceGatewayOverrideKey &&
				strings.EqualFold(overrideKeyNormalizer.Replace(key), recipe.InferenceGatewayOverrideKey) {

				return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("component %q: override key %q is not recognised; the inference gateway declaration key is %q",
						ref.Name, key, recipe.InferenceGatewayOverrideKey))
			}
		}
	}
	if ref.InferenceGateway == nil && !legacy {
		return InferenceGatewayProfile{}, false, nil
	}
	profile := InferenceGatewayProfile{
		Component:   ref.Name,
		GatewayName: DefaultInferenceGatewayName,
		Probe:       GatewayProbeServiceEndpoints,
	}
	// sources records which declaration set each field, for its error.
	path := "inferenceGateway"
	sources := map[string]string{}
	if typed := ref.InferenceGateway; typed != nil {
		for _, field := range []struct{ key, value string }{
			{inferenceGatewayClassField, typed.GatewayClass},
			{inferenceGatewayNameField, typed.Gateway},
			{inferenceGatewayDataPlaneField, string(typed.DataPlane)},
		} {
			if field.value == "" {
				continue
			}
			if err := applyInferenceGatewayField(&profile, ref.Name, path, field.key, field.value); err != nil {
				return InferenceGatewayProfile{}, false, err
			}
			sources[field.key] = path
		}
	}
	if legacy {
		path = "overrides." + recipe.InferenceGatewayOverrideKey
		fields, ok := raw.(map[string]any)
		if !ok {
			return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %s must be a mapping", ref.Name, path))
		}
		for _, key := range sortedKeys(fields) {
			s, ok := fields[key].(string)
			if !ok {
				return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("component %q: %s.%s must be a string", ref.Name, path, key))
			}
			if err := applyInferenceGatewayField(&profile, ref.Name, path, key, s); err != nil {
				return InferenceGatewayProfile{}, false, err
			}
			sources[key] = path
		}
	}
	source := func(field string) string {
		if p, ok := sources[field]; ok {
			return p + "." + field
		}
		return "inferenceGateway." + field
	}
	switch {
	case ref.Namespace != "":
		profile.Namespace = ref.Namespace
	case ref.Name == defaultInferenceGatewayProfile.Component:
		// Through v1.x, as v1.5 resolved a saved ref that names none.
		profile.Namespace = defaultInferenceGatewayProfile.Namespace
	}
	if profile.GatewayClass == "" {
		return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q declares %s without %s", ref.Name, path, inferenceGatewayClassField))
	}
	if profile.GatewayName == "" {
		return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q: %s may not be empty", ref.Name, source(inferenceGatewayNameField)))
	}
	if profile.Namespace == "" {
		return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q is an inference gateway but has no resolved namespace; set componentRef.namespace or the registry defaultNamespace", ref.Name))
	}
	// The names are rendered into the kubectl reproduction commands the
	// inference-gateway check records on its evidence page and used as API
	// object names by both consumers, so a value that is not a Kubernetes
	// object name (a leading dash reads as a flag) is refused here, at
	// resolution, rather than inside a validator Job.
	for _, check := range []struct {
		field, value string
		problems     []string
	}{
		{source(inferenceGatewayClassField), profile.GatewayClass, validation.IsDNS1123Subdomain(profile.GatewayClass)},
		{source(inferenceGatewayNameField), profile.GatewayName, validation.IsDNS1123Subdomain(profile.GatewayName)},
		{"namespace", profile.Namespace, validation.IsDNS1123Label(profile.Namespace)},
	} {
		if len(check.problems) > 0 {
			return InferenceGatewayProfile{}, false, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %s %q is not a valid Kubernetes name: %s",
					ref.Name, check.field, check.value, strings.Join(check.problems, "; ")))
		}
	}
	return profile, true, nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
