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
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/derive"
	v1 "aicr.run/pkg/validator/v1"
)

// kubeflowTrainerComponent is the registry name of the Kubeflow Trainer
// component, whose pin the NCCL checks self-install.
const kubeflowTrainerComponent = "kubeflow-trainer"

// deriveCatalogInputs fills vi.Catalog from the Validator's recipe catalog,
// replacing any value the input carried. The checks listed in
// v1.CatalogInputVersion read their expectations from it, so they describe
// the catalog the caller selected and not the one built into their image.
// What only the expected-resources check reads is derived only when phases
// will run that check, so a manifest it alone renders cannot fail a run
// that leaves it out.
//
// Errors:
//   - the provider's error, or ErrCodeInternal, when the catalog cannot be
//     read or a manifest cannot be rendered. Nothing has been written to the
//     cluster yet.
func (v *Validator) deriveCatalogInputs(ctx context.Context, phases []Phase, vi *v1.ValidationInput) error {
	if vi == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "deriving check inputs from the recipe catalog")
	}
	registry, err := recipe.GetComponentRegistryFor(v.dataProvider)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load the component registry for check inputs")
	}
	inputs := &v1.CatalogInputs{}
	if trainer := registry.Get(kubeflowTrainerComponent); trainer != nil {
		inputs.KubeflowTrainerVersion = trainer.Helm.DefaultVersion
	}
	if slices.Contains(phases, PhaseDeployment) && !v.skipsCheck(v1.ExpectedResourcesCheckName) &&
		v1.DeclaresCheck(vi, PhaseDeployment, v1.ExpectedResourcesCheckName) {

		components, err := derive.Components(ctx, v.dataProvider, vi.ComponentRefs)
		if err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to derive the "+v1.ExpectedResourcesCheckName+" check's inputs from the recipe catalog")
		}
		inputs.Components = components
	}
	vi.Catalog = inputs
	return nil
}
