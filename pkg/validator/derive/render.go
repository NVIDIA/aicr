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
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// RendersNoObjects reports whether the component's manifests, read from dp,
// render zero Kubernetes objects under its effective values — the shape of a
// values-gated component (ADR-015: the component set is constant across
// profile values; a non-selected value renders an empty release). A static
// health-check assert cannot see value gates and would fail on a healthy
// cluster where the render is deliberately empty.
func RendersNoObjects(goCtx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef) (bool, error) {
	if len(ref.ManifestFiles) == 0 {
		// Nothing to render — leave the assert in place so its own failure
		// surfaces the problem.
		return false, nil
	}
	values, err := recipe.GetComponentValuesWithContext(goCtx, dp, &ref)
	if err != nil {
		return false, errors.Wrap(errors.ErrCodeInternal,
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
	for _, path := range ref.ManifestFiles {
		// Preserve the validator cancellation contract: reads and renders in
		// this loop must stop once the deployment phase is canceled.
		select {
		case <-goCtx.Done():
			return false, errors.Wrap(errors.ErrCodeTimeout,
				"deriving check inputs canceled during gated health-check evaluation", goCtx.Err())
		default:
		}
		content, err := recipe.GetManifestContentWithContext(goCtx, dp, path)
		if err != nil {
			return false, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to load manifest %s for component %s", path, ref.Name), err)
		}
		rendered, rerr := manifest.Render(content, renderInput)
		if rerr != nil {
			// Fail closed: a render error must not be read as "renders nothing".
			return false, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to render manifest %s for component %s with effective values", path, ref.Name), rerr)
		}
		if renderedYAMLHasObjects(string(rendered)) {
			return false, nil
		}
	}
	return true, nil
}

// renderedYAMLHasObjects reports whether rendered YAML contains at least one
// non-empty document (comment-only and whitespace-only documents count as
// empty), mirroring the bundler's empty-release detection.
func renderedYAMLHasObjects(rendered string) bool {
	for _, doc := range strings.Split(rendered, "\n---") {
		for _, line := range strings.Split(doc, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") && trimmed != "---" {
				return true
			}
		}
	}
	return false
}
