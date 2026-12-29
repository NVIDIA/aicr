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
	"fmt"
	"slices"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// Names shared with recipes/components/nktp/values.yaml and
// recipes/components/nktp/manifests/nodewright-servicemonitor.yaml.
const (
	nktpComponentName               = "nktp"
	nodewrightOperatorComponentName = "nodewright-operator"
	nodewrightMonitorKey            = "nodewrightServiceMonitor"
	nodewrightMonitorNamespaceKey   = "namespace"
	nodewrightMonitorManifestPath   = "components/nktp/manifests/nodewright-servicemonitor.yaml"
)

// omitNodewrightMonitorForHelmOp drops the monitor from nktp when the bundle
// is for Fleet HelmOps, which can deploy only repository charts. Without this
// the optional monitor would make every recipe with nktp unbundlable there.
func (r *bundleRun) omitNodewrightMonitorForHelmOp(recipeResult *recipe.RecipeResult) {
	if r.Config.Deployer() != config.DeployerFleet || r.Config.FleetMode() != config.FleetModeHelmOp {
		return
	}
	for i := range recipeResult.ComponentRefs {
		ref := &recipeResult.ComponentRefs[i]
		if ref.Name != nktpComponentName || !slices.Contains(ref.ManifestFiles, nodewrightMonitorManifestPath) {
			continue
		}
		// Cloned because the caller's recipe shares the slice.
		ref.ManifestFiles = slices.DeleteFunc(slices.Clone(ref.ManifestFiles),
			func(path string) bool { return path == nodewrightMonitorManifestPath })
		r.appendWarning(warnNodewrightMonitorOmitted, nktpComponentName,
			"--fleet-mode helmop cannot deploy raw manifests, so this bundle leaves out the ServiceMonitor for "+
				nodewrightOperatorComponentName+" and NKTP does not collect its metrics; use --fleet-mode gitrepo to keep it")
	}
}

// enforceNodewrightMonitorOwnership rejects --set, --set-json, --set-file, and
// --dynamic on the namespace InjectNodewrightMonitorNamespace writes.
func (b *DefaultBundler) enforceNodewrightMonitorOwnership(recipeResult *recipe.RecipeResult) error {
	return b.enforceOwnedPaths(recipeResult, recipe.OwnershipDomain{
		Name: "the bundler, which writes the namespace the recipe gives " + nodewrightOperatorComponentName,
		Paths: map[string][]string{
			nktpComponentName: {nodewrightMonitorKey + "." + nodewrightMonitorNamespaceKey},
		},
	})
}

// InjectNodewrightMonitorNamespace writes the namespace the recipe installs
// nodewright-operator in into the nktp values, mutating values in place. The
// scraper sends its token to every Service the monitor selects, so the monitor
// must name no other namespace. DefaultBundler.Make and
// Client.BundleComponents both call it.
//
// platform is every component the platform runs, not only those in values, so
// a partial bundle still finds nodewright. When the platform does not run
// nodewright it writes nothing, and the monitor does not render. It fails with
// ErrCodeInvalidRequest when the values already set the namespace, or when
// nodewright has none.
func InjectNodewrightMonitorNamespace(
	provider recipe.DataProvider,
	platform []recipe.ComponentRef,
	values map[string]map[string]any,
) error {

	monitor, ok := values[nktpComponentName][nodewrightMonitorKey].(map[string]any)
	if !ok {
		return nil
	}
	if _, set := monitor[nodewrightMonitorNamespaceKey]; set {
		return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s.%s cannot be set: the bundler writes the namespace the recipe gives %s",
			nodewrightMonitorKey, nodewrightMonitorNamespaceKey, nodewrightOperatorComponentName),
			map[string]any{errCtxKeyComponent: nktpComponentName})
	}
	for _, ref := range platform {
		if ref.Name != nodewrightOperatorComponentName || !ref.IsEnabled() {
			continue
		}
		namespace := ref.Namespace
		if namespace == "" {
			registry, err := recipe.GetComponentRegistryFor(provider)
			if err != nil {
				return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
					"failed to load component registry for the nodewright monitor namespace")
			}
			if comp := registry.Get(ref.Name); comp != nil {
				namespace = comp.Helm.DefaultNamespace
			}
		}
		if namespace == "" {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"component %q has no namespace, so its ServiceMonitor cannot select it -- set its namespace in the recipe",
				ref.Name))
		}
		monitor[nodewrightMonitorNamespaceKey] = namespace
		return nil
	}
	return nil
}
