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
	"aicr.run/pkg/valuepath"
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

// declaredImages returns the launched images d, ref's parsed images.yaml,
// declares for the deployment ref describes. For charts entries they are
// those of the entry bom.DeclaredImages.ChartFor selects for the chart
// repository, chart and version ref deploys, less the ones withoutGatedOff
// leaves out, as resolveLaunched resolves them against renders. renders holds
// the rendered documents of the component, and values the values its chart was
// rendered with. For manifests entries they are those of each entry whose
// operator image is in manifestImages, the container images ref's rendered
// manifests run. An operator image no entry names is the user's own, which
// replaces a declared one. It is no error. It adds no launched image, and a
// warning and a gap to ci because the images it launches are unknown. There is
// neither when it comes from another repository path and another declared
// operator still runs. A nil d declares nothing.
//
// The following declare nothing and add a warning and a gap to ci:
//   - readErr, the error of a read of the file that failed
//   - a file with no charts entry for the deployed chart version, or one in
//     which several entries from other repositories match, unless no entry
//     lists launched images, since then no declared image is omitted
//   - a file with charts entries on a component that deploys no external
//     Helm chart
//
// It returns an ErrCodeInvalidRequest error for a file with values entries or
// operator blocks, which it does not read yet, for a launched image of a
// manifests entry with a template, for manifests entries on a component that
// deploys a chart or a Kustomize source, and, for a file with manifests
// entries, for a reference in manifestImages that does not parse.
func declaredImages(ref recipe.ComponentRef, d *bom.DeclaredImages, readErr error, manifestImages []string,
	values map[string]any, renders [][]byte, ci *ComponentImages) ([]string, error) {

	if readErr != nil {
		warnGap(ci, "declared images omitted", readErr, false)
		return nil, nil
	}
	if d == nil {
		return nil, nil
	}
	if len(d.Values) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q has values entries in %s, which mirror list does not read yet, so it cannot list the "+
				"images they declare", ref.Name, bom.DeclaredImagesFile))
	}
	if d.HasChartOperators() {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q has operator blocks in %s, which mirror list does not read yet, so it cannot list the "+
				"images they launch", ref.Name, bom.DeclaredImagesFile))
	}
	if image, operatorImage, ok := d.TemplatedManifestImage(); ok {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q: launched image %s of the %s entry for operator image %s has a template, which "+
				"nothing resolves for a manifests entry", ref.Name, image, bom.DeclaredImagesFile, operatorImage))
	}
	if len(d.Manifests) > 0 {
		// A render that runs no container runs no operator.
		if deployedType(ref) == bom.TypeManifest && len(manifestImages) == 0 {
			return nil, nil
		}
		launched, err := d.LaunchedFor(bom.DeployedComponent{
			Type:           deployedType(ref),
			Repository:     ref.Source,
			Chart:          ref.EffectiveChart(),
			Version:        ref.Version,
			ManifestImages: manifestImages,
		})
		if err != nil && !bom.IsUndeclaredOperator(err) {
			return nil, err
		}
		for _, image := range manifestImages {
			if _, parseErr := parseImage(fmt.Sprintf("component %q runs container image", ref.Name), image); parseErr != nil {
				return nil, parseErr
			}
		}
		if err != nil {
			warnGap(ci, "declared images omitted", err, false)
		}
		return resolveLaunched(ci, launched, nil), nil
	}
	if !ref.HasExternalChart() {
		warnGap(ci, "declared images omitted", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q declares images in %s but deploys no Helm chart", ref.Name, bom.DeclaredImagesFile)), false)
		return nil, nil
	}
	entry, err := d.ChartFor(ref.Source, ref.EffectiveChart(), ref.Version)
	if err != nil {
		if !slices.ContainsFunc(d.Charts, func(c bom.DeclaredChart) bool { return len(c.Launched) > 0 }) {
			return nil, nil
		}
		warnGap(ci, "declared images omitted", err, false)
		return nil, nil
	}
	return resolveLaunched(ci, withoutGatedOff(ci, ref.Name, entry.Launched, values), renders), nil
}

// withoutGatedOff returns the images in launched, those of the named
// component, less each whose enabledBy path is false in values. An image whose
// path is not set in values stays, since the chart's own default may turn it
// on. One whose path bom.GateOn cannot read as a bool stays with a warning
// added to ci, since the list must not miss an image the chart may deploy.
func withoutGatedOff(ci *ComponentImages, name string, launched []bom.DeclaredImage,
	values map[string]any) []bom.DeclaredImage {

	return slices.DeleteFunc(slices.Clone(launched), func(i bom.DeclaredImage) bool {
		on, err := bom.GateOn(i.EnabledBy, values)
		if err != nil {
			warn(ci, name, "declared image "+i.Image+" listed, since its enabledBy does not turn it off", err)
			return false
		}
		if on {
			return false
		}
		_, set := valuepath.Get(values, *i.EnabledBy)
		return set
	})
}

// deployedType returns how ref deploys, as bom.TypeKustomize, bom.TypeHelm for
// an external Helm chart, or bom.TypeManifest for neither.
func deployedType(ref recipe.ComponentRef) string {
	switch {
	case ref.Type == recipe.ComponentTypeKustomize:
		return bom.TypeKustomize
	case ref.HasExternalChart():
		return bom.TypeHelm
	}
	return bom.TypeManifest
}

// resolveLaunched returns the reference bom.DeclaredImage.Resolve gives each
// image in launched in renders, the rendered documents of ci's component. An
// image with no template is its Image. A templated image is its Image, with a
// warning and a gap added to ci, when:
//   - its template does not resolve, one warning naming the image and any
//     enabledBy it has
//   - renders is empty or does not index, one warning for all such images
func resolveLaunched(ci *ComponentImages, launched []bom.DeclaredImage, renders [][]byte) []string {
	var rc *bom.RenderedContainers
	if slices.ContainsFunc(launched, func(i bom.DeclaredImage) bool { return i.Template != "" }) {
		var err error
		if len(renders) == 0 {
			err = errors.New(errors.ErrCodeUnavailable, "no chart render to resolve their templates against")
		} else if rc, err = bom.IndexRenderedContainers(renders...); err != nil {
			err = errors.Wrap(errors.ErrCodeInvalidRequest, "index the chart render", err)
		}
		if err != nil {
			warnGap(ci, "declared images listed at their default references", err, false)
		}
	}
	out := make([]string, 0, len(launched))
	for _, i := range launched {
		ref := i.Image
		if rc != nil {
			resolved, err := i.Resolve(rc)
			if err != nil {
				gate := ""
				if i.EnabledBy != nil {
					gate = ", which " + *i.EnabledBy + " turns on,"
				}
				warnGap(ci, "declared image "+i.Image+gate+" listed at its default reference", err, false)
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

// warnGap logs msg and err for ci's component and adds them to ci as a warning
// and a gap, one that fails aicr mirror list by default when enforced is set.
func warnGap(ci *ComponentImages, msg string, err error, enforced bool) {
	slog.Warn(msg, logKeyComponent, ci.Component, "error", err)
	ci.addGap(msg, err, enforced)
}
