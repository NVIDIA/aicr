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

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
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
// the optional monitor would make every recipe with nktp unbundlable there. It
// reports whether it dropped the manifest, for warnNodewrightMonitorOmission.
func (r *bundleRun) omitNodewrightMonitorForHelmOp(recipeResult *recipe.RecipeResult) bool {
	if r.Config.Deployer() != config.DeployerFleet || r.Config.FleetMode() != config.FleetModeHelmOp {
		return false
	}
	omitted := false
	for i := range recipeResult.ComponentRefs {
		ref := &recipeResult.ComponentRefs[i]
		if ref.Name != nktpComponentName || !slices.Contains(ref.ManifestFiles, nodewrightMonitorManifestPath) {
			continue
		}
		// Cloned because the caller's recipe shares the slice.
		ref.ManifestFiles = slices.DeleteFunc(slices.Clone(ref.ManifestFiles),
			func(path string) bool { return path == nodewrightMonitorManifestPath })
		omitted = true
	}
	return omitted
}

// warnNodewrightMonitorOmission warns that omitNodewrightMonitorForHelmOp
// dropped the monitor, unless the monitor would have rendered nothing. values
// are the component values after InjectNodewrightMonitorNamespace.
func (r *bundleRun) warnNodewrightMonitorOmission(
	ctx context.Context,
	recipeResult *recipe.RecipeResult,
	values map[string]map[string]any,
) error {

	ref := recipeResult.GetComponentRef(nktpComponentName)
	if ref == nil {
		return nil
	}
	provider := recipeResult.DataProvider()
	content, err := recipe.GetManifestContentWithContext(ctx, provider, nodewrightMonitorManifestPath)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to read manifest "+nodewrightMonitorManifestPath)
	}
	rendered, err := RenderNodewrightMonitor(provider, *ref, values[nktpComponentName], nodewrightMonitorManifestPath, content)
	if err != nil {
		return err
	}
	if len(rendered) == 0 {
		return nil
	}
	r.appendWarning(warnNodewrightMonitorOmitted, nktpComponentName,
		"--fleet-mode helmop cannot deploy raw manifests, so this bundle leaves out the ServiceMonitor for "+
			nodewrightOperatorComponentName+" and NKTP does not collect its metrics; use --fleet-mode gitrepo to keep it")
	return nil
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
		namespace, err := monitorComponentNamespace(provider, ref)
		if err != nil {
			return err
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

// monitorComponentNamespace returns the namespace of ref, or its registry
// default when the recipe gives none. It is empty when neither names one.
func monitorComponentNamespace(provider recipe.DataProvider, ref recipe.ComponentRef) (string, error) {
	if ref.Namespace != "" {
		return ref.Namespace, nil
	}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry for the nodewright monitor namespace")
	}
	if comp := registry.Get(ref.Name); comp != nil {
		return comp.Helm.DefaultNamespace, nil
	}
	return "", nil
}

// RenderNodewrightMonitor renders content when path is the nodewright
// ServiceMonitor, and returns any other manifest unchanged. Client.BundleComponents
// calls it because it has no Helm release to render the template: the release
// and chart data come from ref, as they do in a bundle. values are ref's
// values after InjectNodewrightMonitorNamespace. The result is nil when the
// monitor is off or the platform does not run nodewright.
func RenderNodewrightMonitor(
	provider recipe.DataProvider,
	ref recipe.ComponentRef,
	values map[string]any,
	path string,
	content []byte,
) ([]byte, error) {

	if path != nodewrightMonitorManifestPath {
		return content, nil
	}
	namespace, err := monitorComponentNamespace(provider, ref)
	if err != nil {
		return nil, err
	}
	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName: ref.Name,
		Namespace:     namespace,
		ChartName:     ref.EffectiveChart(),
		ChartVersion:  deployer.NormalizeVersionWithDefault(helm.ChartVersion(ref.Source, ref.Version)),
		Values:        values,
	})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to render manifest "+path)
	}
	objects, err := manifest.ReadObjects(rendered)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to read rendered manifest "+path)
	}
	// With the monitor off only the template's comments are left.
	if len(objects) == 0 {
		return nil, nil
	}
	return rendered, nil
}
