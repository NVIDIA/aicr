// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package config

import (
	"fmt"
	"path/filepath"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

// Validate checks that an AICRConfig is well-formed and that all enumerated
// values are recognized by the corresponding recipe / bundler parsers.
//
// Validate does NOT check semantic interactions across the recipe and bundle
// commands (for example, that a bundle.input.recipe path actually exists);
// such checks belong to the caller that consumes the config.
func (c *AICRConfig) Validate() error {
	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "config is nil")
	}
	if c.Kind != Kind {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid kind %q: expected %q", c.Kind, Kind))
	}
	if !header.IsSupportedAuthoringAPIVersion(c.APIVersion) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid apiVersion %q%s: expected %q; update the config header to a version accepted by this aicr release",
				c.APIVersion, header.RetirementNote(c.APIVersion), header.GroupVersionV1Beta1))
	}
	if c.Spec.Snapshot == nil && c.Spec.Recipe == nil && c.Spec.Bundle == nil &&
		c.Spec.Validate == nil && c.Spec.Verify == nil {

		return errors.New(errors.ErrCodeInvalidRequest,
			"config has none of spec.snapshot, spec.recipe, spec.bundle, spec.validate, spec.verify; at least one is required")
	}
	if err := c.Spec.Snapshot.validate(); err != nil {
		return err
	}
	if err := c.Spec.Recipe.validate(); err != nil {
		return err
	}
	if err := c.Spec.Bundle.validate(); err != nil {
		return err
	}
	if err := c.Spec.Validate.validate(); err != nil {
		return err
	}
	if err := c.Spec.Verify.validate(); err != nil {
		return err
	}
	if err := c.Spec.validateRecipeBundleHandoff(); err != nil {
		return err
	}
	return nil
}

// validateRecipeBundleHandoff catches a silent footgun in workflow files:
// when both spec.recipe.output.path and spec.bundle.input.recipe are set,
// they typically describe the same artifact (the recipe written by `aicr
// recipe` and consumed by `aicr bundle`). Mismatched paths almost always
// indicate a typo rather than a deliberate two-recipe workflow, so reject
// them up-front. Setting only one side is fine.
//
// Comparison uses filepath.Clean on both sides so equivalent forms like
// "./recipe.yaml" and "recipe.yaml", or "dir//file" and "dir/file", do not
// trigger a false rejection. Mixing absolute and relative paths still
// fails — they are not equivalent without a known base directory.
func (s Spec) validateRecipeBundleHandoff() error {
	if s.Recipe == nil || s.Recipe.Output == nil || s.Recipe.Output.Path == "" {
		return nil
	}
	if s.Bundle == nil || s.Bundle.Input == nil || s.Bundle.Input.Recipe == "" {
		return nil
	}
	if filepath.Clean(s.Recipe.Output.Path) != filepath.Clean(s.Bundle.Input.Recipe) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("spec.recipe.output.path (%q) and spec.bundle.input.recipe (%q) must reference the same file when both are set",
				s.Recipe.Output.Path, s.Bundle.Input.Recipe))
	}
	return nil
}

// Wire-type validation delegates to the same Resolve methods callers use
// to consume the values. There is no parallel parser to maintain — if a
// field parses cleanly here, it will parse cleanly when consumed, and
// vice versa.

func (r *RecipeSpec) validate() error {
	if r == nil {
		return nil
	}
	if r.Criteria != nil && r.Input != nil && r.Input.Snapshot != "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"spec.recipe.criteria and spec.recipe.input.snapshot are mutually exclusive")
	}
	if r.Pools != nil || r.PoolLabelKey != "" {
		if err := recipe.ValidatePoolInputs(r.PoolLabelKey, r.Pools); err != nil {
			return err
		}
		if r.Input != nil && r.Input.Snapshot != "" {
			return errors.New(errors.ErrCodeInvalidRequest, "pool generation does not support snapshot input")
		}
	}
	// Criteria VALUES are deliberately not validated here. Membership is a
	// property of the CriteriaRegistry, and the authoritative registry is
	// per-DataProvider: a value contributed by an external catalog
	// (spec.recipe.data, or --data) only exists once that provider has been
	// constructed and its overlays loaded. Validating against a nil registry
	// checks the EMBEDDED catalog, which rejects every external value —
	// making an external catalog unusable from a config document at all.
	//
	// Phase two runs at consumption, where the registry is known:
	// ResolveCriteriaWithRegistry(reg) below, reached through
	// pkg/client/v1.(*Config).RecipeCriteria and the CLI's
	// applyCriteriaFromConfig. Both criteria-consuming paths go through it,
	// so a bogus value still fails closed — just against the right catalog.
	//
	// Nodes is the exception and stays here: a negative count is malformed
	// regardless of which catalog is in play, so there is nothing to defer.
	if r.Criteria != nil && r.Criteria.Nodes < 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("spec.recipe.criteria.nodes must be >= 0, got %d", r.Criteria.Nodes))
	}
	for i, catalog := range r.Catalogs {
		if strings.TrimSpace(catalog) == "" {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("spec.recipe.catalogs[%d] is empty; use \"nvidia\" or a catalog directory", i))
		}
	}
	if len(r.Catalogs) > 0 && r.ExternalOnly {
		return errors.New(errors.ErrCodeInvalidRequest,
			"spec.recipe.catalogs and spec.recipe.externalOnly are mutually exclusive: externalOnly composes nothing")
	}
	if _, err := recipe.ParseProfileSelection(r.Profile); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			"invalid spec.recipe.profile")
	}
	if _, _, err := r.ResolveRuntimeInventoryMode(); err != nil {
		return err
	}
	if _, _, err := r.ResolveAccountingMode(); err != nil {
		return err
	}
	if _, _, err := r.ResolveGKETCPXOInterfaces(); err != nil {
		return err
	}
	if r.Output != nil && r.Output.Format != "" {
		if serializer.Format(r.Output.Format).IsUnknown() {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid spec.recipe.output.format %q (valid: yaml, json, table)", r.Output.Format))
		}
	}
	return nil
}

func (b *BundleSpec) validate() error {
	if b == nil {
		return nil
	}
	if _, err := b.Resolve(); err != nil {
		return err
	}
	return nil
}

func (v *ValidateSpec) validate() error {
	if v == nil {
		return nil
	}
	if _, err := v.Resolve(); err != nil {
		return err
	}
	return nil
}

func (v *VerifySpec) validate() error {
	if v == nil {
		return nil
	}
	if _, err := v.Resolve(); err != nil {
		return err
	}
	return nil
}

func (s *SnapshotSpec) validate() error {
	if s == nil {
		return nil
	}
	if _, err := s.Resolve(); err != nil {
		return err
	}
	if s.Output != nil && s.Output.Format != "" {
		if serializer.Format(s.Output.Format).IsUnknown() {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid spec.snapshot.output.format %q (valid: yaml, json, table)", s.Output.Format))
		}
	}
	return nil
}
