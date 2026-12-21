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

package validator

import (
	"context"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/derive"
	v1 "aicr.run/pkg/validator/v1"
)

// kubeflowTrainerComponent is the registry name of the Kubeflow Trainer
// component, whose pin the NCCL checks self-install.
const kubeflowTrainerComponent = "kubeflow-trainer"

// DeriveCatalogInputs fills vi.Catalog from the recipe catalog dp serves (nil
// reads the embedded catalog), replacing any value the input carried, and
// fills vi.ComponentRefs' inference gateway declarations from its registry as
// recipe.FillInferenceGateways does. The checks listed in
// v1.CatalogInputVersion that read vi.Catalog take their expectations from it
// and fail without it; the inference-gateway and inference-perf checks read
// the componentRefs' declarations instead and, without one, fall back to
// agentgateway by name.
// Validator.ValidatePhases and ValidatePhase do this themselves; a controller
// that calls EnsureDataConfigMaps and plans the Jobs itself must call it
// first, with the provider it resolved the recipe from and the validator
// catalog it plans from. What only the expected-resources
// or secondary-network-attachment check reads is derived when vi declares an
// entry of cat that runs that check, under any name and in any phase.
//
// Errors:
//   - ErrCodeInvalidRequest when cat is nil, or when a network manifest
//     declares different networks or IPPool subnets as Flux renders it than
//     as the local bundle formats do.
//   - the provider's error, or ErrCodeInternal, when the catalog cannot be
//     read or a manifest cannot be rendered.
//   - ErrCodeCanceled or ErrCodeTimeout when ctx ends.
func DeriveCatalogInputs(ctx context.Context, dp recipe.DataProvider, cat *catalog.ValidatorCatalog, vi *v1.ValidationInput) error {
	if cat == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "a validator catalog is required to derive check inputs")
	}
	return deriveCatalogInputs(ctx, dp, vi, checksToDerive{
		components:        runsCheck(cat, PhaseOrder, vi, v1.ExpectedResourcesCheckName, nil),
		secondaryNetworks: runsCheck(cat, PhaseOrder, vi, v1.SecondaryNetworkAttachmentCheckName, nil),
	})
}

// deriveCatalogInputs is DeriveCatalogInputs for this Validator's catalog
// and run: what only one check reads is derived only when phases will run
// that check, so a manifest it alone renders cannot fail a run that leaves it
// out. Nothing has been written to the cluster yet.
func (v *Validator) deriveCatalogInputs(ctx context.Context, cat *catalog.ValidatorCatalog, phases []Phase, vi *v1.ValidationInput) error {
	checks := checksToDerive{
		components:        runsCheck(cat, phases, vi, v1.ExpectedResourcesCheckName, v.skipsCheck),
		secondaryNetworks: runsCheck(cat, phases, vi, v1.SecondaryNetworkAttachmentCheckName, v.skipsCheck),
	}
	if v.bundleDir != "" {
		deployment, err := derive.ReadDeployment(ctx, v.bundleDir)
		if err != nil {
			return err
		}
		checks.deployment = deployment
	}
	return deriveCatalogInputs(ctx, v.dataProvider, vi, checks)
}

// preflightBundle reads the bundle WithBundle names before the no-cluster
// short-circuit, so a directory that is not a bundle fails every run, not
// only one that derives secondary networks from it.
func (v *Validator) preflightBundle(ctx context.Context) error {
	if v.bundleDir == "" {
		return nil
	}
	_, err := derive.ReadDeployment(ctx, v.bundleDir)
	return err
}

// checksToDerive says which check-specific inputs a run needs: those of
// expected-resources (CatalogInputs.Components) and of
// secondary-network-attachment (CatalogInputs.SecondaryNetworks).
type checksToDerive struct {
	components        bool
	secondaryNetworks bool
	// deployment is the bundle that deployed the recipe, or nil
	// (derive.SecondaryNetworksDeployed).
	deployment *derive.Deployment
}

// runsCheck reports whether vi declares, in one of phases, an entry of cat
// that runs check and that skipped, when given, does not withhold. An entry
// can run a check in a phase other than the stock one, under any name.
func runsCheck(cat *catalog.ValidatorCatalog, phases []Phase, vi *v1.ValidationInput, check string, skipped func(string) bool) bool {
	if cat == nil {
		return false
	}
	for _, phase := range phases {
		for _, entry := range v1.FilterEntriesByValidation(cat.ForPhase(phase), phase, vi) {
			if entry.Check() == check && (skipped == nil || !skipped(entry.Name)) {
				return true
			}
		}
	}
	return false
}

func deriveCatalogInputs(ctx context.Context, dp recipe.DataProvider, vi *v1.ValidationInput, checks checksToDerive) error {
	if vi == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "deriving check inputs from the recipe catalog")
	}
	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load the component registry for check inputs")
	}
	// An input built from refs that predate the declaration names its
	// gateway only by component, and a partial one lacks fields; the registry
	// this run selected completes both.
	vi.ComponentRefs = recipe.FillInferenceGateways(registry, vi.ComponentRefs)
	inputs := &v1.CatalogInputs{}
	if trainer := registry.Get(kubeflowTrainerComponent); trainer != nil {
		inputs.KubeflowTrainerVersion = trainer.Helm.DefaultVersion
	}
	if checks.components {
		derived, err := derive.Components(ctx, dp, vi.ComponentRefs)
		if err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to derive the "+v1.ExpectedResourcesCheckName+" check's inputs from the recipe catalog")
		}
		inputs.Components = derived
	}
	if checks.secondaryNetworks {
		networks, err := derive.SecondaryNetworksDeployed(ctx, dp, vi.ComponentRefs, checks.deployment)
		if err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to derive the "+v1.SecondaryNetworkAttachmentCheckName+" check's inputs from the recipe catalog")
		}
		inputs.SecondaryNetworks = networks
	}
	vi.Catalog = inputs
	return nil
}
