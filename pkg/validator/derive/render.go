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

package derive

import (
	"context"
	"fmt"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

// RendersNoObjects reports whether the component's manifests, read from dp,
// render zero Kubernetes objects under its effective values — the shape of a
// values-gated component (ADR-015: the component set is constant across
// profile values; a non-selected value renders an empty release). A static
// health-check assert cannot see value gates and would fail on a healthy
// cluster where the render is deliberately empty.
func RendersNoObjects(goCtx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef) (bool, error) {
	if len(ref.ManifestFiles) == 0 {
		// Nothing to render — leave the assert in place so its own failure
		// surfaces the problem.
		return false, nil
	}
	values, err := recipe.GetComponentValuesWithContext(goCtx, dp, &ref)
	if err != nil {
		return false, catalogReadError(goCtx, err,
			fmt.Sprintf("failed to resolve effective values for component %s", ref.Name))
	}
	renderInput := componentRenderInput(ref, values)
	for _, path := range ref.ManifestFiles {
		if !v1.DeploysObjects(path) {
			continue
		}
		// Preserve the validator cancellation contract: reads and renders in
		// this loop must stop once the deployment phase is canceled.
		select {
		case <-goCtx.Done():
			return false, errors.WrapCtxErr(goCtx.Err(), errors.ErrCodeTimeout,
				"deriving check inputs interrupted during gated health-check evaluation")
		default:
		}
		content, err := recipe.GetManifestContentWithContext(goCtx, dp, path)
		if err != nil {
			return false, catalogReadError(goCtx, err,
				fmt.Sprintf("failed to load manifest %s for component %s", path, ref.Name))
		}
		rendered, rerr := manifest.Render(content, renderInput)
		if rerr != nil {
			// Fail closed: a render error must not be read as "renders nothing".
			return false, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to render manifest %s for component %s with effective values", path, ref.Name), rerr)
		}
		objects, oerr := renderedObjects(rendered)
		if oerr != nil {
			return false, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to read objects from manifest %s for component %s", path, ref.Name), oerr)
		}
		if len(objects) > 0 {
			return false, nil
		}
	}
	return true, nil
}
