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
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/valuepath"
)

// rejectMixedDynamicManifestValues checks selected files before rendering:
// a switch that renders a manifest empty cannot turn it back on at install
// time. A manifest read alone says nothing about whether the chart also
// reads the path. Only use declarations for the exact chart version in the recipe.
func rejectMixedDynamicManifestValues(result *recipe.RecipeResult, cfg *config.Config,
	dynamic map[string][]string, values map[string]map[string]any) error {

	deployer := cfg.Deployer()
	// Flux renders the manifests at reconcile time. Plain Argo CD rejects
	// --dynamic and Fleet HelmOp does not deploy local manifests.
	if len(dynamic) == 0 || deployer == config.DeployerFlux || deployer == config.DeployerArgoCD ||
		(deployer == config.DeployerFleet && cfg.FleetMode() == config.FleetModeHelmOp) {

		return nil
	}
	registry, err := recipe.GetComponentRegistryFor(result.DataProvider())
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "load component registry for dynamic manifest values")
	}
	for _, ref := range result.ComponentRefs {
		paths := dynamic[ref.Name]
		if len(paths) == 0 || !ref.HasExternalChart() || len(ref.PreManifestFiles)+len(ref.ManifestFiles) == 0 {
			continue
		}
		comp := registry.Get(ref.Name)
		rules := comp.ManifestValuesFor(ref)
		prefix := ""
		if deployer == config.DeployerArgoCDHelm && cfg.VendorCharts() {
			// The Argo CD parent also accepts the wrapped subchart spelling.
			prefix = ref.EffectiveChart() + "."
		}
		files := slices.Concat(ref.PreManifestFiles, ref.ManifestFiles)
		templated := hasUserTemplates(rules.TemplateInputs, values[ref.Name], paths, prefix)
		reads := slices.Concat(rules.ChartReads, rules.TemplateInputs)
		for _, path := range slices.Compact(slices.Sorted(slices.Values(paths))) {
			key := strings.TrimPrefix(path, prefix)
			if chartReadsPath(reads, path, prefix) {
				continue
			}
			file := manifestReadingValue(files, rules.ManifestOnly, key)
			if file == "" || templated {
				slog.Warn("Cannot tell whether the chart reads this --dynamic path. "+
					"Keeping it dynamic, but install-time changes cannot update the attached manifests",
					"component", ref.Name, "path", path, "deployer", deployer)
				continue
			}
			return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"--dynamic is not supported for component %q at path %q with deployer %q. "+
					"The chart does not read this value and %q is rendered at bundle time. "+
					"Set %s:%s at bundle time with --set for a scalar or --set-json for a list or object",
				ref.Name, path, deployer, file, overridePrefixFor(comp), key),
				map[string]any{errCtxKeyComponent: ref.Name})
		}
	}
	return nil
}

// In a vendored Argo CD Helm bundle the whole subchart can be dynamic,
// as well as individual paths with or without the subchart prefix.
func chartReadsPath(reads []string, path, prefix string) bool {
	for _, read := range reads {
		if overridePathsIntersect(path, read) || (prefix != "" && overridePathsIntersect(path, prefix+read)) {
			return true
		}
	}
	return false
}

// A chart can evaluate user-supplied templates against all of its values.
// Check dynamic inputs too, since the template may arrive at install time.
func hasUserTemplates(inputs []string, values map[string]any, paths []string, prefix string) bool {
	for _, input := range inputs {
		if v, ok := valuepath.Get(values, input); ok && !isEmptyValue(v) {
			return true
		}
	}
	return slices.ContainsFunc(paths, func(path string) bool { return chartReadsPath(inputs, path, prefix) })
}

func manifestReadingValue(files []string, rules map[string][]string, key string) string {
	for _, file := range files {
		if matchesManifestValue(rules[filepath.ToSlash(filepath.Clean(file))], key) {
			return file
		}
	}
	return ""
}

// A manifest may read every entry in a map, such as Slurm's enroot.env.
// Match descendants only when declared. A parent can contain shared values.
func matchesManifestValue(rules []string, key string) bool {
	for _, rule := range rules {
		if rule == key || (strings.HasSuffix(rule, ".*") && strings.HasPrefix(key, strings.TrimSuffix(rule, "*"))) {
			return true
		}
	}
	return false
}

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
