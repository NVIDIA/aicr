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

package aicr

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"

	"aicr.run/pkg/bundler"
	bundlerconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
)

// Mirror inventory is the last SDK parity gap under #2016 (#2025). Air-gap
// tooling needs the set of images and charts a recipe references, and that was
// reachable only by importing pkg/mirror directly.
//
// Rendering is deliberately NOT part of this surface. YAML, JSON, Hauler and
// Zarf output stay in pkg/cli: they are presentation formats aimed at specific
// downstream tools, and freezing them here would commit the SDK to third-party
// schemas it does not control. Callers receive the data and render it however
// their pipeline needs.
//
// Trust maintenance (`aicr trust update`) stays CLI-only for the same kind of
// reason, recorded on #2025: the underlying TUF refresh cannot stop its
// background work when a caller cancels, so publishing it would hand SDK
// consumers a context that does not mean what contexts mean everywhere else in
// this package.

// MirrorInventory is the set of artifacts a recipe references.
//
// Facade-owned rather than an alias: pkg/mirror.MirrorList carries JSON and
// YAML struct tags that define the shape of the CLI's published output, so
// aliasing it would freeze that serialization as SDK contract.
type MirrorInventory struct {
	// Images is the global sorted, deduplicated set of container images.
	Images []string

	// Charts lists the Helm charts the recipe references.
	Charts []MirrorChart

	// Components breaks the images down by the component that references
	// them, including any non-fatal discovery warnings.
	Components []MirrorComponent

	// RecipeVersion is the CLI version that generated the recipe.
	RecipeVersion string

	// Criteria is a human-readable summary of the recipe criteria.
	Criteria string
}

// IncompleteError returns an ErrCodeInvalidRequest error that wraps the Err of
// each gap in the inventory's components, or nil when there is none. It counts
// every gap when strict is set, and only the enforced ones otherwise, as aicr
// mirror list does by default. A nil inventory is an error.
func (i *MirrorInventory) IncompleteError(strict bool) error {
	if i == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "mirror inventory is nil")
	}
	var causes []error
	for _, component := range i.Components {
		for _, gap := range component.Gaps {
			if strict || gap.Enforced {
				causes = append(causes, gap.Err)
			}
		}
	}
	if len(causes) == 0 {
		return nil
	}
	return errors.Wrap(errors.ErrCodeInvalidRequest, "the image list is incomplete", stderrors.Join(causes...))
}

// MirrorChart describes a Helm chart artifact a recipe needs.
type MirrorChart struct {
	Name       string
	Repository string
	Chart      string
	Version    string
	Namespace  string
}

// MirrorComponent groups discovered images by the component referencing them.
type MirrorComponent struct {
	Component string

	// Type is "helm" or "kustomize".
	Type string

	Images []string

	// Warnings records non-fatal problems found while discovering this
	// component, such as a chart that rendered with warnings, an
	// images.yaml with no entry for the deployed chart version or operator
	// image, a declared image template that does not resolve, or an image in a
	// manifest that is not valid. Discovery succeeded; these are reported rather
	// than raised so one noisy chart does not fail an otherwise usable inventory.
	Warnings []string

	// Gaps holds the warnings that mean Images may lack an image or name one at
	// a reference other than the one deployed, except those about a manifest
	// image that is not valid. MirrorCheck leaves it empty.
	Gaps []MirrorGap
}

// MirrorGap is one reason a component's images may be incomplete.
type MirrorGap struct {
	// Err is an ErrCodeInvalidRequest error that names the component and wraps
	// the cause.
	Err error

	// Enforced reports whether the gap fails aicr mirror list by default. Any
	// other gap is a warning by default until v2.0.0.
	Enforced bool
}

// MirrorValueOverride sets one component value before discovery.
//
// Facade-owned rather than pkg/bundler/config.ComponentPath: exposing that type
// in a public signature would put an internal package in the frozen SDK
// surface, so every field it gains or loses becomes an SDK semver event for a
// package the SDK does not own.
type MirrorValueOverride struct {
	// Component is the value-override key for the component, matching what
	// `--set <component>:<path>=<value>` accepts.
	Component string

	// Path is the dotted path within that component's values.
	Path string

	// Value is the override. Nil marks the path dynamic (the `--dynamic`
	// form) rather than setting it, which is why this is a pointer: an empty
	// string is a legitimate value distinct from "no value".
	Value *string
}

// MirrorTypedValueOverride sets one component value to a list, an object or a
// scalar before discovery.
type MirrorTypedValueOverride struct {
	// Component is the value-override key for the component, matching what
	// `--set-json <component>:<path>=<json>` accepts.
	Component string

	// Path is the dotted path within that component's values. It cannot be
	// "enabled", which only a MirrorValueOverride sets.
	Path string

	// Value is the override, in the types encoding/json decodes into an any.
	// Nil sets the path to null.
	Value any
}

// MirrorInventoryOption configures a mirror inventory request.
type MirrorInventoryOption func(*mirrorInventoryOptions)

type mirrorInventoryOptions struct {
	valueOverrides []MirrorValueOverride
	typedOverrides []MirrorTypedValueOverride
	kubeVersion    string
}

// WithMirrorValueOverrides applies component value overrides before discovery.
//
// Overrides matter here because they change the answer: disabling a
// sub-component removes its images from the inventory, so a caller mirroring
// for an air-gapped install must pass the same overrides they will bundle with
// or they will mirror the wrong set. An override with Path "enabled" and
// Value "false" drops the component and every image its images.yaml declares.
// For a component with no chart or Kustomize source, an override that changes
// the operator image its manifests run also changes which entry's images are
// listed. Otherwise an image a component declares in its images.yaml follows
// overrides only through a template that resolves in the chart render, or an
// enabledBy, which leaves the image out when its value is false.
//
// MirrorInventory returns an ErrCodeInvalidRequest error when an override with
// a Value names a component the recipe does not declare, disables, or loses to
// an "enabled" override of "false". This check accepts that override itself on
// any component the recipe declares.
func WithMirrorValueOverrides(overrides []MirrorValueOverride) MirrorInventoryOption {
	return func(o *mirrorInventoryOptions) {
		o.valueOverrides = overrides
	}
}

// WithMirrorTypedValueOverrides applies list, object and scalar overrides of
// component values before discovery, as `aicr bundle` applies --set-json and
// --set-file. They apply after the ones WithMirrorValueOverrides gives. An
// object merges into the object at its path, where a null member deletes its
// key, and a list or scalar replaces what is there. The last override with the
// same Component and Path wins, and one under a component's name wins over one
// under its alias. MirrorInventory returns an ErrCodeInvalidRequest error when
// one has the path "enabled" or names a component the inventory does not list.
func WithMirrorTypedValueOverrides(overrides []MirrorTypedValueOverride) MirrorInventoryOption {
	return func(o *mirrorInventoryOptions) {
		o.typedOverrides = overrides
	}
}

// WithMirrorKubeVersion pins the Kubernetes version charts render against.
//
// Charts branch on .Capabilities.KubeVersion, so an unset version can discover
// a different image set than the cluster will actually pull. When omitted, the
// version is derived from the recipe's own constraints.
func WithMirrorKubeVersion(version string) MirrorInventoryOption {
	return func(o *mirrorInventoryOptions) {
		o.kubeVersion = version
	}
}

// MirrorInventory discovers every container image and Helm chart a recipe
// references, by rendering its charts and manifests and scanning the result.
// It adds the images each component declares in its images.yaml for the
// chart version it deploys, or, for a component with no chart or Kustomize
// source, for the container images its rendered manifests run, which it lists
// too. Manifests that run no container add no declared image. An operator
// image that replaces a declared one is listed without the images declared for
// the one it replaces, and with a warning because the images it launches are
// unknown. There is no warning when it comes from another repository path and
// another declared operator still runs. An image whose enabledBy the
// component's values set to false is left out. An image with a template is
// listed at the reference the template resolves to in the chart render, and
// one with no template, or whose template does not resolve, at the reference
// the file names, the latter with a warning. It fails on a component's values
// that do not load, on a value override that does not apply to them, on a
// manifest that does not render, on a malformed images.yaml, on manifests
// entries that have an image with a template or whose component deploys a chart
// or Kustomize source, and on manifests of a component with manifests entries
// that cannot be read or run a container image that is not a valid reference.
//
// A chart, manifest, declaration or Kustomize source whose images are not all
// found is a MirrorGap on its component and no error. Call IncompleteError to
// refuse an inventory with gaps. A manifest image that is not valid is left out
// with a warning and no gap.
//
// This performs real work: it renders every component's chart. Callers should
// pass a context with a deadline appropriate to the recipe's size.
func (c *Client) MirrorInventory(
	ctx context.Context,
	rec *RecipeResult,
	opts ...MirrorInventoryOption,
) (*MirrorInventory, error) {

	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if rec == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"recipe is required to discover mirror inventory")
	}

	// Discovery renders every component's chart, so a closed Client must be
	// rejected before that work starts, and an in-flight run must keep Close
	// from returning underneath it.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	settings := &mirrorInventoryOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(settings)
		}
	}

	internal := rec.Resolved()
	if internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe could not be read")
	}

	// An explicit version wins; otherwise fall back to the recipe's own
	// constraints, which is what the CLI has always done.
	kubeVersion := settings.kubeVersion
	if kubeVersion == "" {
		kubeVersion = mirror.KubeVersionFromConstraints(internal.Constraints)
	}

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	resolver, err := mirrorValueResolver(ctx, internal, settings)
	if err != nil {
		return nil, err
	}

	lister := mirror.NewLister(
		mirror.WithVersion(c.version),
		mirror.WithValueResolver(resolver),
		mirror.WithKubeVersion(kubeVersion),
	)

	discovered, err := lister.Discover(ctx, internal)
	if err != nil {
		return nil, err
	}
	return wrapMirrorList(discovered), nil
}

// mirrorValueResolver returns the bundler that resolves rec's component values
// with the overrides of settings. It announces an override that sets the tuning
// accelerator in its earlier spelling. It returns an error when a typed
// override sets a component's enabled toggle, when an override names a
// component discovery does not list, and when there are overrides and rec is
// not valid or its component registry does not load, since the registry holds
// the aliases an override can name a component by.
func mirrorValueResolver(ctx context.Context, rec *recipe.RecipeResult, settings *mirrorInventoryOptions) (*bundler.DefaultBundler, error) {
	typed := make([]bundlerconfig.TypedComponentPath, 0, len(settings.typedOverrides))
	for _, override := range settings.typedOverrides {
		// The bundler refuses this only for a component whose values it
		// resolves, and discovery does not resolve every component's.
		if override.Path == bundlerconfig.ComponentEnabledKey {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%q turns component %q on or off and must be set with WithMirrorValueOverrides, not WithMirrorTypedValueOverrides",
				override.Path, override.Component))
		}
		typed = append(typed, bundlerconfig.TypedComponentPath(override))
	}
	cfg := bundlerconfig.NewConfig(
		bundlerconfig.WithValueOverridePaths(toInternalOverrides(settings.valueOverrides)),
		bundlerconfig.WithValueOverridesTypedPaths(typed))
	resolver, err := bundler.New(bundler.WithConfig(cfg))
	if err != nil {
		return nil, err
	}
	if set := cfg.ValueOverrides(); len(set) > 0 || len(typed) > 0 {
		// Validation changes the recipe, so it runs on a copy.
		validated := *rec
		validated.ComponentRefs = slices.Clone(rec.ComponentRefs)
		if err := validated.PrepareAndValidateWithContext(ctx); err != nil {
			return nil, err
		}
		// Typed overrides apply after the scalar ones, so the last typed value
		// of a path is the one to announce. One that is not a string leaves
		// no spelling to announce.
		for _, override := range typed {
			if set[override.Component] == nil {
				set[override.Component] = make(map[string]string)
			}
			set[override.Component][override.Path], _ = override.Value.(string)
		}
		if notice, deprecated := recipe.DeprecatedTunedOverride(set, rec.DataProvider()); deprecated {
			warnDeprecation(notice)
		}
		// A recipe with no components has no alias to resolve.
		if _, err := recipe.GetComponentRegistryFor(rec.DataProvider()); err != nil && len(rec.ComponentRefs) > 0 {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to resolve component aliases for mirror overrides")
		}
		if err := resolver.RejectIneffectiveOverrides(&validated, "image list"); err != nil {
			return nil, err
		}
	}
	return resolver, nil
}

// toInternalOverrides projects facade overrides onto the bundler's shape.
func toInternalOverrides(overrides []MirrorValueOverride) []bundlerconfig.ComponentPath {
	if overrides == nil {
		return nil
	}
	internal := make([]bundlerconfig.ComponentPath, 0, len(overrides))
	for _, override := range overrides {
		internal = append(internal, bundlerconfig.ComponentPath{
			Component: override.Component,
			Path:      override.Path,
			Value:     override.Value,
		})
	}
	return internal
}

// wrapMirrorList projects the internal discovery result onto facade types.
func wrapMirrorList(list *mirror.MirrorList) *MirrorInventory {
	if list == nil {
		return nil
	}

	inventory := &MirrorInventory{
		Images:        append([]string(nil), list.Images...),
		RecipeVersion: list.Metadata.RecipeVersion,
		Criteria:      list.Metadata.Criteria,
	}

	for _, chart := range list.Charts {
		inventory.Charts = append(inventory.Charts, MirrorChart{
			Name:       chart.Name,
			Repository: chart.Repository,
			Chart:      chart.Chart,
			Version:    chart.Version,
			Namespace:  chart.Namespace,
		})
	}

	for _, component := range list.Components {
		var gaps []MirrorGap
		for _, gap := range component.Gaps {
			gaps = append(gaps, MirrorGap(gap))
		}
		inventory.Components = append(inventory.Components, MirrorComponent{
			Component: component.Component,
			Type:      component.Type,
			Images:    append([]string(nil), component.Images...),
			Warnings:  append([]string(nil), component.Warnings...),
			Gaps:      gaps,
		})
	}
	return inventory
}
