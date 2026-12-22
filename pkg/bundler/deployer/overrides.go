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

package deployer

import (
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// ComponentOverride is how a deployer installs one component where the
// component's registry deploy block (recipe.ComponentDeployConfig) changes the
// deployer's defaults. A field left at its zero value keeps the default.
type ComponentOverride struct {
	// Wait is whether to block on the release's workloads, as the registry
	// declares it; nil keeps the deployer's own setting.
	Wait *bool
	// Timeout is the declared helm timeout as written, such as "20m"; empty
	// means the default applies.
	Timeout string
	// TimeoutSeconds is Timeout in seconds; zero means the default applies.
	TimeoutSeconds int
	// MaxRetries is deploy.sh's install attempt count; zero means the default
	// applies.
	MaxRetries int
}

// ComponentOverrides returns the overrides the component registry bound to
// provider declares, keyed by component name; a nil provider reads the
// embedded registry. Callers key by the PARENT component, so a primary
// release and its injected -pre / -post / -readiness folders inherit the same
// override.
func ComponentOverrides(provider recipe.DataProvider) (map[string]ComponentOverride, error) {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load the component registry for deploy overrides")
	}
	out := make(map[string]ComponentOverride)
	for _, comp := range registry.Components {
		if ov, ok := OverrideFrom(comp.Deploy); ok {
			out[comp.Name] = ov
		}
	}
	return out, nil
}

// Async reports whether the component is installed without waiting on its
// workloads.
func (ov ComponentOverride) Async() bool {
	return ov.Wait != nil && !*ov.Wait
}

// OverrideFrom converts a registry deploy block into the override deployers
// apply, and reports whether it changes any default.
func OverrideFrom(d recipe.ComponentDeployConfig) (ComponentOverride, bool) {
	if !d.HasOverride() {
		return ComponentOverride{}, false
	}
	var wait *bool
	if d.Wait != nil {
		declared := *d.Wait
		wait = &declared
	}
	return ComponentOverride{
		Wait:           wait,
		Timeout:        d.Timeout,
		TimeoutSeconds: int(d.TimeoutDuration() / time.Second),
		MaxRetries:     d.MaxRetries,
	}, true
}
