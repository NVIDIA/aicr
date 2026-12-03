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

package mirror

import (
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/component"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// declaredImages returns the images ref's images.yaml declares for the chart
// it deploys, or for a manifest-only ref, for the operator image in scanned,
// and for the values its values entries key on. loadValues returns ref's
// resolved values and is called only when the file needs them. An image with
// an enabledBy path is omitted when that path is unset or false in those
// values. An image with a template is listed at the reference it resolves to
// in renders, the component's chart render and manifests. A component with no
// images.yaml declares nothing.
//
// A file that cannot be read, or that has no entry for the deployed chart
// version, operator image or value, declares nothing and adds a warning to
// ci, the way a chart that fails to render does. A template that does not
// resolve lists the image at its default reference with a warning. It returns
// an error for a malformed file, a values load failure or a canceled ctx.
func declaredImages(
	ctx context.Context,
	dp recipe.DataProvider,
	ref recipe.ComponentRef,
	loadValues func() (map[string]any, error),
	scanned []string,
	renders [][]byte,
	ci *ComponentImages,
) ([]string, error) {

	p := path.Join("components", ref.Name, bom.DeclaredImagesFile)
	readCtx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	data, err := recipe.GetManifestContentWithContext(readCtx, dp, p)
	cancel()
	switch {
	case err == nil:
	case stderrors.Is(err, fs.ErrNotExist):
		return nil, nil
	case ctx.Err() != nil:
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read "+p)
	default:
		warn(ci, ref.Name, "declared images omitted", err)
		return nil, nil
	}
	d, err := bom.ParseDeclaredImages(ref.Name, data)
	if err != nil {
		return nil, err
	}

	chartRef := ref.Type == recipe.ComponentTypeHelm && ref.HasExternalChart()
	var values map[string]any
	if chartRef || len(d.Values) > 0 {
		if values, err = loadValues(); err != nil {
			return nil, err
		}
	}

	dep := bom.Deployment{Images: scanned, Lookup: func(p string) (any, bool) { return component.GetValueByPath(values, p) }}
	if chartRef {
		dep.Repository, dep.Chart, dep.Version = ref.Source, ref.EffectiveChart(), ref.Version
	}
	images, err := d.ImagesFor(dep)
	if err != nil {
		warn(ci, ref.Name, "declared images omitted", err)
		return nil, nil
	}

	var (
		containers *bom.RenderedContainers
		indexErr   error
	)
	out := make([]string, 0, len(images))
	for _, i := range images {
		if i.EnabledBy != "" && gateOff(values, i.EnabledBy) {
			continue
		}
		if i.Template != "" && containers == nil && indexErr == nil {
			containers, indexErr = bom.IndexRenderedContainers(renders...)
		}
		resolved, resolveErr := i.Resolve(containers)
		if i.Template != "" && indexErr != nil {
			resolveErr = indexErr
		}
		if resolveErr != nil {
			warn(ci, ref.Name, "declared image "+i.Image+" listed at its default reference", resolveErr)
			resolved = i.Image
		}
		out = append(out, resolved)
	}
	return out, nil
}

// warn logs msg and err for the named component and adds them to ci's
// warnings.
func warn(ci *ComponentImages, name, msg string, err error) {
	slog.Warn(msg, logKeyComponent, name, "error", err)
	ci.Warnings = append(ci.Warnings, fmt.Sprintf("%s: %v", msg, err))
}

// gateOff reports whether the value at the dot-separated path in values is
// unset or false. Helm deploys a subchart whose condition value is not a bool,
// and a null deletes the chart's default so the subchart deploys, so any other
// value counts as on, as does a null or non-map value on the way to the path.
func gateOff(values map[string]any, valuePath string) bool {
	v, state := recipe.ValueAtPath(values, valuePath)
	b, isBool := v.(bool)
	return state == recipe.PathAbsent || (isBool && !b)
}
