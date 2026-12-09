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
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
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
		return nil, catalogReadError(goCtx, err,
			fmt.Sprintf("failed to resolve effective values for component %s", ref.Name))
	}

	renderInput := componentRenderInput(ref, values)

	seen := make(map[string]bool)
	var names []string
	for _, path := range ref.ManifestFiles {
		if !v1.DeploysObjects(path) {
			continue
		}
		select {
		case <-goCtx.Done():
			return nil, errors.WrapCtxErr(goCtx.Err(), errors.ErrCodeTimeout,
				"deriving check inputs interrupted while rendering Nodewright manifests")
		default:
		}
		content, err := recipe.GetManifestContentWithContext(goCtx, dp, path)
		if err != nil {
			return nil, catalogReadError(goCtx, err,
				fmt.Sprintf("failed to load manifest %s for component %s", path, ref.Name))
		}
		rendered, rerr := manifest.Render(content, renderInput)
		if rerr != nil {
			// Fail closed: a render error must not be read as "no CRs to verify".
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to render manifest %s for component %s with effective values", path, ref.Name), rerr)
		}
		found, perr := nodewrightNamesFromRendered(rendered)
		if perr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to read Nodewright CRs from manifest %s for component %s", path, ref.Name), perr)
		}
		for _, name := range found {
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

// nodewrightKinds are the kinds of a Nodewright CR: Skyhook, and NodeWright
// from nodewright-operator v0.18.0.
var nodewrightKinds = []string{"Skyhook", "NodeWright"}

// nodewrightNamesFromRendered returns the metadata.name of every Nodewright
// CR in rendered manifest content, including one wrapped in a List. It reads
// structure, not formatting, so a quoted kind, another indent or a leading
// directive names the same CR. Other objects are skipped.
//
// A document that does not decode, or a Nodewright CR without a name, is an
// error. Reporting it as no CR would read as every CR suppressed by the
// values, which the check accepts without looking at the cluster.
func nodewrightNamesFromRendered(rendered []byte) ([]string, error) {
	objects, err := renderedObjects(rendered)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, object := range objects {
		kind, _ := object["kind"].(string)
		if !slices.Contains(nodewrightKinds, kind) {
			continue
		}
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		if name == "" {
			return nil, errors.New(errors.ErrCodeInternal,
				fmt.Sprintf("a rendered %s document has no metadata.name", kind))
		}
		names = append(names, name)
	}
	return names, nil
}
