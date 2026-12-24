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
	"slices"
	"strings"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// ReadDeclaredImages returns the parsed images.yaml of the named component as
// dp holds it, or nil when the component has none. A nil dp reads the
// embedded catalog. It returns:
//   - an ErrCodeInvalidRequest error when name is not a single path segment,
//     and the error of bom.ParseDeclaredImages when the file is invalid
//   - an ErrCodeTimeout or ErrCodeCanceled error when ctx or the read deadline
//     ends
//   - the error of recipe.GetManifestContentWithContext when the read fails
//     otherwise, which keeps the provider's code, or is ErrCodeInternal when
//     the provider's error has none
func ReadDeclaredImages(ctx context.Context, dp recipe.DataProvider, name string) (*bom.DeclaredImages, error) {
	d, readErr, err := readDeclaredImages(ctx, dp, name)
	if readErr != nil {
		return nil, readErr
	}
	return d, err
}

// readDeclaredImages is ReadDeclaredImages with the error of a read that fails
// for a reason other than ctx or the read deadline returned apart, as readErr.
func readDeclaredImages(ctx context.Context, dp recipe.DataProvider, name string) (
	d *bom.DeclaredImages, readErr, err error) {

	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component name %q is not a single path segment", name))
	}
	p := path.Join("components", name, bom.DeclaredImagesFile)
	readCtx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	defer cancel()
	data, err := recipe.GetManifestContentWithContext(readCtx, dp, p)
	// A provider may return content after the deadline, so ctx is checked
	// before the read result.
	switch {
	case readCtx.Err() != nil:
		return nil, nil, errors.WrapCtxErr(readCtx.Err(), errors.ErrCodeTimeout, "read "+p)
	case err == nil:
	case stderrors.Is(err, fs.ErrNotExist):
		return nil, nil, nil
	default:
		return nil, err, nil
	}
	d, err = bom.ParseDeclaredImages(name, data)
	return d, nil, err
}

// declaredImages returns the launched images of the entry in ref's images.yaml
// that bom.DeclaredImages.ChartFor selects for the chart repository, chart and
// version ref deploys, as resolveLaunched resolves them against renders, the
// rendered documents of the component. A component with no images.yaml
// declares nothing.
//
// The following declare nothing and add a warning to ci:
//   - a file that cannot be read
//   - a file with no entry for the deployed chart version, or one in which
//     several entries from other repositories match, unless no entry lists
//     launched images, since then no declared image is omitted
//   - a file with charts entries on a component that deploys no external
//     Helm chart
//
// It returns the other errors of ReadDeclaredImages, and an
// ErrCodeInvalidRequest error for a file with manifests entries or an image
// with enabledBy, which it does not read yet.
func declaredImages(ctx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef, renders [][]byte, ci *ComponentImages) ([]string, error) {
	d, readErr, err := readDeclaredImages(ctx, dp, ref.Name)
	if readErr != nil {
		warn(ci, ref.Name, "declared images omitted", readErr)
		return nil, nil
	}
	if err != nil || d == nil {
		return nil, err
	}
	if len(d.Manifests) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q has manifests entries in %s, which mirror list does not read yet, so it cannot "+
				"list the images their operator launches", ref.Name, bom.DeclaredImagesFile))
	}
	if image, gated := d.GatedImage(); gated {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q gates image %s with enabledBy in %s, which mirror list does not read yet, so it "+
				"cannot tell whether the deployment runs the image or which values its template resolves against",
			ref.Name, image, bom.DeclaredImagesFile))
	}
	if !ref.HasExternalChart() {
		warn(ci, ref.Name, "declared images omitted", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q declares images in %s but deploys no Helm chart", ref.Name, bom.DeclaredImagesFile)))
		return nil, nil
	}
	entry, err := d.ChartFor(ref.Source, ref.EffectiveChart(), ref.Version)
	if err != nil {
		if !slices.ContainsFunc(d.Charts, func(c bom.DeclaredChart) bool { return len(c.Launched) > 0 }) {
			return nil, nil
		}
		warn(ci, ref.Name, "declared images omitted", err)
		return nil, nil
	}
	return resolveLaunched(ci, ref.Name, entry.Launched, renders), nil
}

// resolveLaunched returns the reference bom.DeclaredImage.Resolve gives each
// image in launched in renders, the rendered documents of the named
// component. An image with no template is its Image. A templated image is its
// Image, with a warning added to ci, when:
//   - its template does not resolve, one warning naming the image
//   - renders is empty or does not index, one warning for all such images
func resolveLaunched(ci *ComponentImages, name string, launched []bom.DeclaredImage, renders [][]byte) []string {
	var rc *bom.RenderedContainers
	if slices.ContainsFunc(launched, func(i bom.DeclaredImage) bool { return i.Template != "" }) {
		var err error
		if len(renders) == 0 {
			err = errors.New(errors.ErrCodeUnavailable, "no chart render to resolve their templates against")
		} else if rc, err = bom.IndexRenderedContainers(renders...); err != nil {
			err = errors.Wrap(errors.ErrCodeInvalidRequest, "index the chart render", err)
		}
		if err != nil {
			warn(ci, name, "declared images listed at their default references", err)
		}
	}
	out := make([]string, 0, len(launched))
	for _, i := range launched {
		ref := i.Image
		if rc != nil {
			resolved, err := i.Resolve(rc)
			if err != nil {
				warn(ci, name, "declared image "+i.Image+" listed at its default reference", err)
			} else {
				ref = resolved
			}
		}
		out = append(out, ref)
	}
	return out
}

// warn logs msg and err for the named component and adds them to ci's
// warnings.
func warn(ci *ComponentImages, name, msg string, err error) {
	slog.Warn(msg, logKeyComponent, name, "error", err)
	ci.Warnings = append(ci.Warnings, fmt.Sprintf("%s: %v", msg, err))
}
