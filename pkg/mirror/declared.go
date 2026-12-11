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
	"strings"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// declaredImages returns the launched images of the entry in ref's images.yaml
// that bom.DeclaredImages.ChartFor selects for the chart repository, chart and
// version ref deploys, at the references the file names. A component with no
// images.yaml declares nothing.
//
// The following declare nothing and add a warning to ci:
//   - a file that cannot be read
//   - a file with no entry for the deployed chart version, or one in which
//     several entries from other repositories match
//   - a file on a component that deploys no external Helm chart
//
// It returns an ErrCodeInvalidRequest error for a component name that is not
// a single path segment, for a malformed file, or for manifests entries on a
// component that is not a manifest-only Helm component, and an error when ctx
// or the read deadline ends.
func declaredImages(ctx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef, ci *ComponentImages) ([]string, error) {
	if ref.Name == "" || ref.Name == "." || ref.Name == ".." || strings.ContainsAny(ref.Name, `/\`) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component name %q is not a single path segment", ref.Name))
	}
	p := path.Join("components", ref.Name, bom.DeclaredImagesFile)
	readCtx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	defer cancel()
	data, err := recipe.GetManifestContentWithContext(readCtx, dp, p)
	// A provider may return content after the deadline, so ctx is checked
	// before the read result.
	switch {
	case readCtx.Err() != nil:
		return nil, errors.WrapCtxErr(readCtx.Err(), errors.ErrCodeTimeout, "read "+p)
	case err == nil:
	case stderrors.Is(err, fs.ErrNotExist):
		return nil, nil
	default:
		warn(ci, ref.Name, "declared images omitted", err)
		return nil, nil
	}
	d, err := bom.ParseDeclaredImages(ref.Name, data)
	if err != nil {
		return nil, err
	}
	if len(d.Manifests) > 0 && !ref.IsManifestOnlyHelm() {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q deploys a Helm chart or a Kustomize source, but its %s has manifests entries, "+
				"which only a component with neither takes", ref.Name, bom.DeclaredImagesFile))
	}
	if !ref.HasExternalChart() {
		warn(ci, ref.Name, "declared images omitted", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q declares images in %s but deploys no Helm chart", ref.Name, bom.DeclaredImagesFile)))
		return nil, nil
	}
	entry, err := d.ChartFor(ref.Source, ref.EffectiveChart(), ref.Version)
	if err != nil {
		warn(ci, ref.Name, "declared images omitted", err)
		return nil, nil
	}
	out := make([]string, 0, len(entry.Launched))
	for _, i := range entry.Launched {
		out = append(out, i.Image)
	}
	return out, nil
}

// warn logs msg and err for the named component and adds them to ci's
// warnings.
func warn(ci *ComponentImages, name, msg string, err error) {
	slog.Warn(msg, logKeyComponent, name, "error", err)
	ci.Warnings = append(ci.Warnings, fmt.Sprintf("%s: %v", msg, err))
}
