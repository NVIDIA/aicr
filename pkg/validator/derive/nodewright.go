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
	"regexp"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// NodewrightCRNames derives the set of Nodewright CR names the component is
// expected to deploy, by reading each ManifestFile through dp, rendering it
// with the component's effective Helm values, and extracting the
// metadata.name of every Nodewright resource in the rendered output.
//
// Rendering (not raw-template scanning) is what makes the result value-aware:
// a CR that the effective values gate off — e.g. tuningEnabled=false
// suppressing the whole tuning Skyhook on a single-package tuning manifest
// (tuning-gke.yaml / tuning-generic.yaml) — drops out of the render and is
// therefore not asserted on a deliberately-untuned cluster (issue #1844). This
// stays fail-closed: the render reflects the effective values, so any CR those
// values keep still appears here and is verified.
//
// Values are resolved from the ref (base values.yaml → ValuesFile → inline
// Overrides) through dp, mirroring how the bundler renders these manifests.
func NodewrightCRNames(goCtx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef) ([]string, error) {
	values, err := recipe.GetComponentValuesWithContext(goCtx, dp, &ref)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to resolve effective values for component %s", ref.Name), err)
	}

	chartName := ref.Chart
	if chartName == "" {
		chartName = ref.Name
	}
	renderInput := manifest.RenderInput{
		ComponentName: ref.Name,
		Namespace:     ref.Namespace,
		ChartName:     chartName,
		ChartVersion:  ref.Version,
		Values:        values,
	}

	seen := make(map[string]bool)
	var names []string
	for _, path := range ref.ManifestFiles {
		select {
		case <-goCtx.Done():
			return nil, errors.Wrap(errors.ErrCodeTimeout,
				"deriving check inputs canceled while rendering Nodewright manifests", goCtx.Err())
		default:
		}
		content, err := recipe.GetManifestContentWithContext(goCtx, dp, path)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to load manifest %s for component %s", path, ref.Name), err)
		}
		rendered, rerr := manifest.Render(content, renderInput)
		if rerr != nil {
			// Fail closed: a render error must not be read as "no CRs to verify".
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to render manifest %s for component %s with effective values", path, ref.Name), rerr)
		}
		for _, name := range extractNodewrightNamesFromManifest(rendered) {
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

// nodewrightKindRE and nodewrightMetadataNameRE are narrow extractors for Nodewright
// CR names out of a manifest that has been Helm-rendered by NodewrightCRNames
// (so value-gated CRs are already absent). Rendered output is concrete YAML, but
// these line-oriented patterns are retained over a full YAML parse because the
// rendered documents can still carry Helm-hook annotations and blank optional
// blocks, and the templated-name guard below stays as defense in depth in case a
// name ever fails to render to a literal.
//
// These patterns make three chart-shape assumptions that hold across every
// manifest AICR ships today (tuning, no-op, tuning-gke in
// recipes/components/nodewright-customizations/manifests/):
//   - "kind: Skyhook" (or its v0.18.0 rename "kind: NodeWright") sits at column 0.
//   - The metadata.name of each Nodewright is a literal string (not templated)
//     at exactly 2-space indent under a top-level "metadata:" block.
//   - Document separators use a bare "---" on its own line.
//
// If those shapes change, the helper's direct unit tests fail loudly.
var (
	nodewrightKindRE         = regexp.MustCompile(`(?m)^kind:\s*(Skyhook|NodeWright)\s*$`)
	nodewrightDocSeparatorRE = regexp.MustCompile(`(?m)^---\s*$`)
	nodewrightMetadataNameRE = regexp.MustCompile(`(?m)^  name:\s+(\S+)\s*$`)
)

// extractNodewrightNamesFromManifest returns the metadata.name of every Nodewright
// CR declared in a (possibly Helm-templated) manifest file. Names that are
// themselves templated (e.g. "{{ .Chart.Name }}") are skipped — the
// validator cannot evaluate them, and a templated name is never what a
// concrete AICR recipe declares today.
func extractNodewrightNamesFromManifest(content []byte) []string {
	var names []string
	for _, doc := range nodewrightDocSeparatorRE.Split(string(content), -1) {
		if !nodewrightKindRE.MatchString(doc) {
			continue
		}
		m := nodewrightMetadataNameRE.FindStringSubmatch(doc)
		if m == nil {
			continue
		}
		name := strings.Trim(m[1], `"'`)
		if strings.Contains(name, "{{") {
			continue
		}
		names = append(names, name)
	}
	return names
}
