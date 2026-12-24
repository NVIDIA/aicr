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

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// CheckPoolValidationSupported rejects declared experimental pool mode before
// snapshot capture, validator execution or success output. It does not inspect
// live nodes or infer mixed hardware from a legacy recipe.
func CheckPoolValidationSupported(ctx context.Context, components []recipe.ComponentRef, configurations ...*recipe.RecipeConfiguration) error {
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	for _, configuration := range configurations {
		if configuration != nil && configuration.Pools != nil {
			return errors.New(errors.ErrCodeInvalidRequest, "multi-pool validation is not yet supported; recipe and bundle generation remain available")
		}
	}
	for _, component := range components {
		if err := ctx.Err(); err != nil {
			return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "checking pool validation support")
		}
		if declaresPoolConfiguration(component) {
			return errors.New(errors.ErrCodeInvalidRequest,
				"multi-pool validation is not yet supported; recipe and bundle generation remain available")
		}
	}
	return nil
}

func declaresPoolConfiguration(component recipe.ComponentRef) bool {
	switch component.Name {
	case "gpu-operator", "network-operator", "rdma-modules", "sriov-ib-networks":
		// Presence declares pool mode even before bundle-time values fill it.
		if _, declared := component.Overrides["poolConfiguration"]; declared {
			return true
		}
	}
	// Earlier experimental recipes selected these manifests without retaining
	// bundle-time pool values. Reject those saved recipes as well.
	for _, paths := range [][]string{component.PreManifestFiles, component.ManifestFiles} {
		for _, path := range paths {
			switch path {
			case "components/gpu-operator/manifests/nvke-pool-drivers.yaml",
				"components/network-operator/manifests/nic-cluster-policy-nvke-pools.yaml",
				"components/rdma-modules/manifests/nvke-pools.yaml",
				"components/sriov-ib-networks/manifests/nvke-pools.yaml":
				return true
			}
		}
	}
	return false
}
