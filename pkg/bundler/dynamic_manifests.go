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

package bundler

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
)

// rejectFluxDynamicManifestOperator returns an ErrCodeInvalidRequest error
// naming the first manifest-only Helm component of recipeResult, in recipe
// order, that has a path in dynamicValues and whose images.yaml has manifests
// entries, when deployer is Flux. Those entries are chosen by the operator
// image the component's manifests run, and Flux renders the manifests on the
// cluster with the dynamic values. It also returns the errors of
// mirror.ReadDeclaredImages.
func rejectFluxDynamicManifestOperator(ctx context.Context, recipeResult *recipe.RecipeResult,
	deployer config.DeployerType, dynamicValues map[string][]string) error {

	if deployer != config.DeployerFlux {
		return nil
	}
	for _, ref := range recipeResult.ComponentRefs {
		paths := dynamicValues[ref.Name]
		if len(paths) == 0 || !ref.IsManifestOnlyHelm() {
			continue
		}
		d, err := mirror.ReadDeclaredImages(ctx, recipeResult.DataProvider(), ref.Name)
		if err != nil {
			return err
		}
		if d == nil || len(d.Manifests) == 0 {
			continue
		}
		// The paths arrive in no fixed order and may repeat.
		paths = slices.Compact(slices.Sorted(slices.Values(paths)))
		return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"--dynamic is not supported for component %q (paths: %s) with deployer %q. Its %s has manifests "+
				"entries, chosen by the operator image its manifests run, and Flux fills a dynamic value in on "+
				"the cluster after the bundle is built, where the value could change that image. Set the value at bundle time "+
				"instead, with --set, --set-json, or the node scheduling flags such as --system-node-selector "+
				"and --system-node-toleration",
			ref.Name, strings.Join(paths, ", "), deployer, bom.DeclaredImagesFile),
			map[string]any{errCtxKeyComponent: ref.Name})
	}
	return nil
}
