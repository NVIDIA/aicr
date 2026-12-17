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

package validations

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/component"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/recipe"
)

// Snapshot chart value paths for its checkpoint claim.
const (
	snapshotPVCCreatePath = "storage.pvc.create"
	snapshotPVCClassPath  = "storage.pvc.storageClass"
)

// CheckSnapshotSharedStorageClass warns when the bundle leaves Snapshot's
// checkpoint claim without a StorageClass. The chart creates the claim
// ReadWriteMany unless storage.pvc.create is false, and with no class it binds
// only where the cluster's default class supports ReadWriteMany; on a
// block-only default, such as stock EKS's, the operator stays Pending and the
// install stops at the snapshot step. It reads the component's resolved
// values, and the config only for --dynamic and the enabled toggle. A
// --dynamic path on or above the class counts as set, since the operator
// supplies it at install time. A --dynamic storage.pvc.create counts as true,
// since it can be turned on then.
func CheckSnapshotSharedStorageClass(ctx context.Context, componentName string, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config, conditions map[string][]string) ([]string, []error) {
	if recipeResult == nil || !checkConditions(recipeResult, conditions) {
		return nil, nil
	}
	ref := recipeResult.GetComponentRef(componentName)
	if ref == nil {
		return nil, nil
	}
	keys := componentOverrideKeys(componentName, recipeResult.DataProvider())
	if componentDisabled(ref, bundlerConfig, keys) {
		return nil, nil
	}
	values, err := recipeResult.GetValuesForComponentWithContext(ctx, componentName)
	if err != nil {
		return nil, []error{aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("cannot verify the checkpoint store's StorageClass for component %q: failed to resolve its values", componentName))}
	}
	if dynamicOnOrAbove(bundlerConfig, keys, snapshotPVCClassPath) {
		return nil, nil
	}
	createDeferred := dynamicOnOrAbove(bundlerConfig, keys, snapshotPVCCreatePath)
	if create, set := component.GetValueByPath(values, snapshotPVCCreatePath); set && !helm.Truthy(create) && !createDeferred {
		return nil, nil
	}
	if class, ok, _ := resolvedStringValue(values, snapshotPVCClassPath); ok && strings.TrimSpace(class) != "" {
		return nil, nil
	}
	state := "the checkpoint store is a ReadWriteMany claim with no StorageClass"
	if createDeferred {
		state = snapshotPVCCreatePath + " is deferred to install time with --dynamic, where it can create a " +
			"ReadWriteMany claim with no StorageClass"
	}
	msg := fmt.Sprintf("%s: %s, so it binds only "+
		"if the cluster's default StorageClass supports ReadWriteMany, and a block-only default such as stock EKS's "+
		"leaves the operator Pending. Set --shared-storage-class <class>, or use an existing ReadWriteMany claim "+
		"with --set %s:%s=false --set %s:storage.pvc.name=<claim>",
		componentName, state, componentName, snapshotPVCCreatePath, componentName)
	slog.Warn("snapshot checkpoint claim has no StorageClass", logKeyComponent, componentName)
	return []string{msg}, nil
}

// dynamicOnOrAbove reports whether a --dynamic path for the component is path
// itself or one of its parents, so the operator supplies path at install time.
// A path below it does not count: path holds a scalar.
func dynamicOnOrAbove(bundlerConfig *config.Config, keys []string, path string) bool {
	for _, hit := range dynamicPathIntersections(bundlerConfig, keys, []string{path}) {
		if hit.path == path || strings.HasPrefix(path, hit.path+".") {
			return true
		}
	}
	return false
}
