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
	"slices"
	"strings"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/component"
	aicrerrors "aicr.run/pkg/errors"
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
// install stops at the snapshot step. It models the bundler's order: recipe
// values, then --set, then --shared-storage-class injected into the
// component's registry sharedStorageClassPaths unless --set names the path,
// then --set-json and --set-file, which can still clear the class. A --dynamic
// path on or above the class counts as set, since the operator supplies it at
// install time. A --dynamic storage.pvc.create counts as true, since it can be
// turned on then.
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
	values, err := snapshotClaimValues(ctx, recipeResult, bundlerConfig, componentName, keys)
	if err != nil {
		return nil, []error{err}
	}
	if dynamicOnOrAbove(bundlerConfig, keys, snapshotPVCClassPath) {
		return nil, nil
	}
	createDeferred := dynamicOnOrAbove(bundlerConfig, keys, snapshotPVCCreatePath)
	if create, set := component.GetValueByPath(values, snapshotPVCCreatePath); set && !helmTruthy(create) && !createDeferred {
		return nil, nil
	}
	if class, ok, _ := resolvedStringValue(values, snapshotPVCClassPath); ok && strings.TrimSpace(class) != "" {
		return nil, nil
	}
	key := componentName
	if len(keys) > 0 {
		key = keys[0]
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
		componentName, state, key, snapshotPVCCreatePath, key)
	slog.Warn("snapshot checkpoint claim has no StorageClass", logKeyComponent, componentName)
	return []string{msg}, nil
}

// snapshotClaimValues returns the component's values as the bundle emits them
// for the checkpoint claim.
func snapshotClaimValues(ctx context.Context, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config, componentName string, keys []string) (map[string]any, error) {
	const purpose = "the checkpoint store's StorageClass"
	values, err := recipeResult.GetValuesForComponentWithContext(ctx, componentName)
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("cannot verify %s for component %q: failed to resolve its values", purpose, componentName))
	}
	if bundlerConfig == nil {
		return values, nil
	}
	explicit := mergeOverridesAcrossKeys(bundlerConfig.ValueOverrides(), keys)
	delete(explicit, config.ComponentEnabledKey)
	if len(explicit) > 0 {
		if applyErr := component.ApplyMapOverrides(values, explicit); applyErr != nil {
			return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("cannot verify %s for component %q: failed to apply --set overrides", purpose, componentName), applyErr)
		}
	}
	if class := bundlerConfig.SharedStorageClass(); class != "" {
		if _, set := explicit[snapshotPVCClassPath]; !set && sharedStorageClassPathRegistered(recipeResult, componentName, snapshotPVCClassPath) {
			// The bundler fails the bundle on a path it cannot write, so an
			// error here has no finding of its own.
			_ = component.ApplyMapOverrides(values, map[string]string{snapshotPVCClassPath: class})
		}
	}
	typed := mergeOverridesAcrossKeys(bundlerConfig.ValueOverridesTyped(), keys)
	delete(typed, config.ComponentEnabledKey)
	if len(typed) > 0 {
		if applyErr := component.ApplyTypedOverrides(values, typed); applyErr != nil {
			return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("cannot verify %s for component %q: failed to apply --set-json/--set-file overrides", purpose, componentName), applyErr)
		}
	}
	return values, nil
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

// sharedStorageClassPathRegistered reports whether path is one of the
// component's registry sharedStorageClassPaths, which --shared-storage-class
// writes.
func sharedStorageClassPathRegistered(recipeResult *recipe.RecipeResult, componentName, path string) bool {
	registry, err := recipe.GetComponentRegistryFor(recipeResult.DataProvider())
	if err != nil {
		return false
	}
	comp := registry.Get(componentName)
	return comp != nil && slices.Contains(comp.GetSharedStorageClassPaths(), path)
}
