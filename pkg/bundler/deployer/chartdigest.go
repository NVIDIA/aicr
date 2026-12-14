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
	"context"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// ResolveChartDigests returns the sha256:<hex> each of refs' chart archive
// must match, keyed by component name, in one registry round-trip (see
// recipe.PinnedArchiveDigest): the registry's helm.defaultDigest for a ref
// that keeps its entry's chart pin, else the ref's own archiveDigest. Refs
// with neither are omitted. Shared by every deployer that vendors charts, so
// verification is identical across bundles.
//
// A registry failure is fatal rather than an empty map: an empty map reads as
// "nothing to verify" and would vendor every chart unchecked. So is a ref
// whose archiveDigest contradicts its registry entry's.
func ResolveChartDigests(
	ctx context.Context,
	dp recipe.DataProvider,
	refs []recipe.ComponentRef,
) (map[string]string, error) {

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout,
			"context canceled before resolving chart digests")
	}
	registry, regErr := recipe.GetComponentRegistryFor(dp)
	if regErr != nil {
		return nil, errors.PropagateOrWrap(regErr, errors.ErrCodeInternal,
			"failed to resolve component registry for chart digests")
	}
	digests := make(map[string]string, len(refs))
	for _, ref := range refs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout,
				"context canceled while resolving chart digests")
		}
		digest, err := recipe.PinnedArchiveDigest(ref, registry.Get(ref.Name))
		if err != nil {
			return nil, err
		}
		if digest != "" {
			digests[ref.Name] = digest
		}
	}
	return digests, nil
}
