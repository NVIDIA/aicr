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

package main

import (
	"archive/tar"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/mod/semver"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/tools/internal/imagefs"
)

const (
	knativeOperatorComponent = "knative-operator"
	knativeServingComponent  = "knative-serving"
	knativeVersionPath       = "version"
	knativeKodataRoot        = "var/run/ko"
	maxImageFileBytes        = 16 << 20
)

// knativeOperatorRepository is the repository of the operator image the
// knative-operator chart deploys. The image holds the manifests the operator
// applies under knativeKodataRoot.
const knativeOperatorRepository = "gcr.io/knative-releases/knative.dev/operator/cmd/operator"

// knativeIngress is the ingress the knative-serving KnativeServing resource
// enables.
const knativeIngress = "kourier"

// imageFileReader returns the files directly under each of dirs in the
// linux/amd64 variant of image, keyed by path.
type imageFileReader func(ctx context.Context, image string, dirs []string) (map[string][]byte, error)

// verifyKnativeKodata compares the images knative-serving's images.yaml
// declares for each Serving release with the images in the manifests the
// operator image in res carries for that release and its Kourier ingress. Any
// difference fails, as does a release the operator image does not bundle. A
// failure to fetch or read the image is a warning on res, which fails a
// strict run.
func verifyKnativeKodata(ctx context.Context, repoRoot string, res *bom.ComponentResult, read imageFileReader) error {
	errCtx := map[string]any{componentContextKey: knativeServingComponent}
	operatorImage, err := knativeOperatorImage(res.Images)
	if err != nil {
		return err
	}
	d, found, err := loadDeclaredImages(repoRoot, knativeServingComponent)
	if err != nil {
		return err
	}
	if !found || len(d.Values) == 0 {
		return errors.NewWithContext(errors.ErrCodeNotFound,
			bom.DeclaredImagesFile+" declares no Serving release", errCtx)
	}
	var dirs []string
	for _, v := range d.Values {
		if v.Path != knativeVersionPath {
			return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s: values entry keys on %s, not %s", bom.DeclaredImagesFile, v.Path, knativeVersionPath), errCtx)
		}
		for _, dir := range knativeReleaseDirs(v.Value) {
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	files, err := read(ctx, operatorImage, dirs)
	if stderrors.Is(err, errors.New(errors.ErrCodeUnavailable, "")) {
		res.Warnings = append(res.Warnings, fmt.Sprintf("read manifests from %s: %v", operatorImage, err))
		return nil
	}
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "read manifests from "+operatorImage)
	}

	var problems []string
	for _, v := range d.Values {
		kodata, kodataErr := knativeKodataImages(files, knativeReleaseDirs(v.Value), operatorImage, v.Value)
		if kodataErr != nil {
			return errors.PropagateOrWrap(kodataErr, errors.ErrCodeInvalidRequest, "read Serving "+v.Value)
		}
		declared := sets.New[string]()
		for _, i := range v.Launched {
			declared.Insert(i.Image)
		}
		for _, i := range sets.List(kodata.Difference(declared)) {
			problems = append(problems, fmt.Sprintf("Serving %s undeclared %s", v.Value, i))
		}
		for _, i := range sets.List(declared.Difference(kodata)) {
			problems = append(problems, fmt.Sprintf("Serving %s not in the operator image %s", v.Value, i))
		}
	}
	if len(problems) > 0 {
		return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q: %s differs from the Serving and %s manifests in %s: %s",
			knativeServingComponent, bom.DeclaredImagesFile, knativeIngress, operatorImage,
			strings.Join(problems, "; ")), errCtx)
	}
	return nil
}

// knativeReleaseDirs returns the operator image directories holding the
// manifests of a Serving release and its Kourier ingress.
func knativeReleaseDirs(release string) []string {
	return []string{
		path.Join(knativeKodataRoot, "knative-serving", release),
		path.Join(knativeKodataRoot, "ingress", majorMinor(release), knativeIngress),
	}
}

// knativeKodataImages returns the images in files under dirs. Each dir must
// hold a manifest, or operatorImage does not bundle release.
func knativeKodataImages(files map[string][]byte, dirs []string, operatorImage, release string) (sets.Set[string], error) {
	kodata := sets.New[string]()
	for _, dir := range dirs {
		found := false
		for p, data := range files {
			if path.Dir(p) != dir {
				continue
			}
			found = true
			set, err := bom.ExtractImageSetFromYAML(data)
			if err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "extract images from "+p, err)
			}
			kodata.Insert(set.Images...)
		}
		if !found {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s holds no manifests under %s, so it does not bundle Serving %s", operatorImage, dir, release))
		}
	}
	return kodata, nil
}

// verifyKnativeResult runs verifyKnativeKodata on the knative-operator result,
// unless the survey has none or that result already has a warning, such as a
// failed render, which fails a strict run.
func verifyKnativeResult(ctx context.Context, repoRoot string, results []bom.ComponentResult, read imageFileReader) error {
	for i := range results {
		if results[i].Name != knativeOperatorComponent || len(results[i].Warnings) > 0 {
			continue
		}
		if err := verifyKnativeKodata(ctx, repoRoot, &results[i], read); err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "verify knative-operator declared images")
		}
	}
	return nil
}

// knativeOperatorImage returns the single image in images from
// knativeOperatorRepository.
func knativeOperatorImage(images []string) (string, error) {
	var found []string
	for _, i := range images {
		named, err := reference.ParseNormalizedNamed(i)
		if err == nil && named.Name() == knativeOperatorRepository {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		return "", errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"expected exactly one %s image in the rendered chart, found %v", knativeOperatorRepository, found),
			map[string]any{componentContextKey: knativeOperatorComponent})
	}
	return found[0], nil
}

// majorMinor returns "1.23" for "1.23.0".
func majorMinor(version string) string {
	return strings.TrimPrefix(semver.MajorMinor("v"+strings.TrimPrefix(version, "v")), "v")
}

// readImageFiles is the imageFileReader that pulls image from its registry.
func readImageFiles(ctx context.Context, image string, dirs []string) (map[string][]byte, error) {
	return imagefs.Read(ctx, image, func(r io.Reader) (map[string][]byte, error) { return filesInTar(r, dirs) })
}

// filesInTar returns the regular files directly under each of dirs in the tar
// stream r, keyed by path. The operator parses every file in those
// directories whatever its extension, so a link or other non-regular entry is
// an error, as is a file larger than maxImageFileBytes.
func filesInTar(r io.Reader, dirs []string) (map[string][]byte, error) {
	files := map[string][]byte{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if stderrors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeUnavailable, "read image filesystem", err)
		}
		file := strings.TrimPrefix(path.Clean("/"+hdr.Name), "/")
		if !slices.Contains(dirs, path.Dir(file)) || hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, errors.New(errors.ErrCodeInvalidRequest, file+" is not a regular file, so its images would go unchecked")
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxImageFileBytes+1))
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeUnavailable, "read "+file, err)
		}
		if len(data) > maxImageFileBytes {
			return nil, errors.New(errors.ErrCodeInvalidRequest, file+" exceeds the image file size limit")
		}
		files[file] = data
	}
}
